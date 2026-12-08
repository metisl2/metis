package signer

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/testrustack"
)

var (
	liveKey        = flag.String("key-arn", "", "existing AWS KMS signing key")
	liveSender     = flag.String("sender", "", "expected Ethereum sender")
	allowedProfile = flag.String("sign-profile", "", "AWS profile authorized to sign")
	deniedProfile  = flag.String("read-profile", "", "AWS profile allowed GetPublicKey and denied Sign")
)

func openProfileKey(ctx context.Context, profile, keyARN string, sender common.Address) (*signing.KMS, error) {
	return signing.OpenKMS(ctx, keyARN, sender, config.WithSharedConfigProfile(profile))
}

// Exercise two real IAM identities against the same key. Inclusion uses the
// pinned geth backend so the acceptance run needs no funded public account.
func TestAWSKMSSigningRoles(t *testing.T) {
	if *liveKey == "" && *liveSender == "" && *allowedProfile == "" && *deniedProfile == "" {
		t.Skip("requires a KMS key and two AWS profiles")
	}
	id, err := arn.Parse(*liveKey)
	if err != nil || id.Region == "" || !common.IsHexAddress(*liveSender) || *allowedProfile == "" || *deniedProfile == "" || *allowedProfile == *deniedProfile {
		t.Fatal("supply a regional key ARN, sender and two distinct AWS profiles")
	}
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "true")
	sender := common.HexToAddress(*liveSender)
	open := func(profile string) Transaction {
		t.Helper()
		k, err := openProfileKey(t.Context(), profile, *liveKey, sender)
		if err != nil {
			t.Fatal(err)
		}
		return Transaction{Key: k}
	}
	signer := open(*allowedProfile)
	included(t, sender, signer)
	reader := open(*deniedProfile)
	chain := big.NewInt(1337)
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: chain, To: &sender, Gas: 21000, GasFeeCap: big.NewInt(1), GasTipCap: big.NewInt(1)})
	_, err = reader.SignTx(t.Context(), tx, types.LatestSignerForChainID(chain))
	var denied smithy.APIError
	if !errors.As(err, &denied) || denied.ErrorCode() != "AccessDeniedException" {
		t.Fatalf("expected KMS Sign access denied, got %v", err)
	}
}

// Exercise the IAM gate's named profile using environment credentials as the source for AssumeRole.
func TestKMSRoleProfile(t *testing.T) {
	endpoint := testrustack.Configure(t)
	keyARN, sender := testrustack.CreateEthereumKey(t, testrustack.KMS(t, testrustack.Region))
	const roleARN = "arn:aws:iam::123456789012:role/operator"
	cfgFile := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(cfgFile, []byte("[profile operator]\nrole_arn="+roleARN+"\ncredential_source=Environment\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfgFile)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	t.Setenv("AWS_ACCESS_KEY_ID", "source-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "source-secret")
	t.Setenv("AWS_SESSION_TOKEN", "source-token")
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	type roleCredentials struct {
		AccessKey string `xml:"AccessKeyId"`
		Token     string `xml:"SessionToken"`
	}
	assumed := make(chan roleCredentials, 1)
	proxy := testrustack.Observe(t, endpoint, func(r *http.Request) {
		auth := r.Header.Get("Authorization")
		token := r.Header.Get("X-Amz-Security-Token")
		if r.Header.Get("X-Amz-Target") == "TrentService.GetPublicKey" {
			select {
			case credentials := <-assumed:
				if !strings.Contains(auth, "Credential="+credentials.AccessKey+"/") || token != credentials.Token {
					t.Error("KMS did not use the assumed role")
				}
			default:
				t.Error("KMS request arrived before AssumeRole")
			}
			return
		}
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		query, queryErr := url.ParseQuery(string(body))
		if err != nil || queryErr != nil || query.Get("Action") != "AssumeRole" || query.Get("RoleArn") != roleARN ||
			!strings.Contains(auth, "Credential=source-key/") || token != "source-token" {
			t.Error("unexpected STS role or source identity")
		}
	})
	proxy.ModifyResponse = func(r *http.Response) error {
		if r.Request.Header.Get("X-Amz-Target") != "" {
			return testrustack.DenyGetPublicKey(r, "test role denied GetPublicKey")
		}
		if r.StatusCode != http.StatusOK {
			return nil
		}
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return err
		}
		var result struct {
			Credentials roleCredentials `xml:"AssumeRoleResult>Credentials"`
		}
		if err := xml.Unmarshal(body, &result); err != nil {
			return err
		}
		if result.Credentials.AccessKey == "" || result.Credentials.Token == "" {
			return errors.New("Rustack returned no role credentials")
		}
		select {
		case assumed <- result.Credentials:
		default:
			return errors.New("unexpected repeated AssumeRole")
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		return nil
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_STS", server.URL)
	t.Setenv("AWS_ENDPOINT_URL_KMS", server.URL)
	key, err := openProfileKey(t.Context(), "operator", keyARN, sender)
	if api, ok := errors.AsType[smithy.APIError](err); key != nil || !ok || api.ErrorCode() != "AccessDeniedException" {
		t.Fatalf("expected GetPublicKey access denial with assumed credentials: %v", err)
	}
}
