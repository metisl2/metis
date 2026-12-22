package signing_test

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/testrustack"
	"github.com/metisl2/metis/txmanager"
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
	open := func(profile string) signing.Transaction {
		t.Helper()
		k, err := openProfileKey(t.Context(), profile, *liveKey, sender)
		if err != nil {
			t.Fatal(err)
		}
		return signing.Transaction{Key: k}
	}
	signer := open(*allowedProfile)
	included(t, sender, signer)
	includedBlob(t, signer)
	reader := open(*deniedProfile)
	chain := big.NewInt(1337)
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: chain, To: &sender, Gas: 21000, GasFeeCap: big.NewInt(1), GasTipCap: big.NewInt(1)})
	_, err = reader.SignTransaction(t.Context(), txmanager.SigningRequest{Domain: txmanager.Domain{ChainID: chain, Sender: sender, Genesis: common.Hash{1}}, IntentID: common.Hash{1}, KeyID: reader.KeyID(), Version: 1, Unsigned: tx, Digest: types.LatestSignerForChainID(chain).Hash(tx)})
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

// A single journaled attempt must not issue multiple Sign requests behind
// the coordinator's back, including when the first signature may exist.
func TestWorkingKMSFailures(t *testing.T) {
	testrustack.Configure(t)
	keyARN, sender := testrustack.CreateEthereumKey(t, testrustack.KMS(t, testrustack.Region))
	chain := big.NewInt(1337)
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: chain, To: &sender, Gas: 21000, GasFeeCap: big.NewInt(1), GasTipCap: big.NewInt(1)})
	req := txmanager.SigningRequest{Domain: txmanager.Domain{ChainID: chain, Sender: sender, Genesis: common.Hash{1}}, IntentID: common.Hash{1}, KeyID: keyARN, Version: 1, Unsigned: tx, Digest: types.LatestSignerForChainID(chain).Hash(tx)}
	for _, tc := range []struct{ name, want string }{
		{"throttle", "ThrottlingException"},
		{"lost-response", "context deadline exceeded"},
		{"wrong-key", "unexpected KMS signing key or algorithm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := smithyhttp.ClientDoFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("X-Amz-Target") != "TrentService.Sign" {
					return http.DefaultClient.Do(r)
				}
				calls++
				if tc.name == "throttle" {
					return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"__type":"ThrottlingException","message":"rate limit"}`))}, nil
				}
				res, err := http.DefaultClient.Do(r)
				if err != nil {
					return nil, err
				}
				body, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if err != nil || res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(keyARN)) {
					t.Fatalf("missing upstream signature: %d %v", res.StatusCode, err)
				}
				if tc.name == "lost-response" {
					return nil, context.DeadlineExceeded
				}
				res.Body = io.NopCloser(bytes.NewReader(bytes.Replace(body, []byte(keyARN), []byte(keyARN+"-other"), 1)))
				return res, nil
			})
			key, err := signing.OpenKMS(t.Context(), keyARN, sender, config.WithHTTPClient(client))
			if err != nil {
				t.Fatal(err)
			}
			signed, err := (signing.Transaction{Key: key}).SignTransaction(t.Context(), req)
			if signed != nil || err == nil || !strings.Contains(err.Error(), tc.want) || calls != 1 {
				t.Fatalf("expected exactly one refused signing attempt, calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestWorkingKMSPermissionExpiresDuringOpen(t *testing.T) {
	endpoint := testrustack.Configure(t)
	arn, sender := testrustack.CreateEthereumKey(t, testrustack.KMS(t, testrustack.Region))
	key := signing.WorkingKey{KMSKeyARN: arn, Sender: sender}
	var reads, signs atomic.Int32
	proxy := testrustack.Observe(t, endpoint, func(r *http.Request) {
		if r.Header.Get("X-Amz-Target") == "TrentService.Sign" {
			signs.Add(1)
		}
	})
	proxy.ModifyResponse = func(r *http.Response) error {
		if r.Request.Header.Get("X-Amz-Target") == "TrentService.GetPublicKey" && reads.Add(1) == 1 {
			// Hold the first successful key lookup past the permit deadline.
			select {
			case <-r.Request.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}
		return nil
	}
	server := httptest.NewServer(proxy)
	defer server.Close()
	t.Setenv("AWS_ENDPOINT_URL_KMS", server.URL)
	ctx := t.Context()
	node := simulated.NewBackend(types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}})
	defer func() { _ = node.Close() }()
	client := node.Client()
	head, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := client.ChainID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	view := txmanager.View{Block: head}
	domain := txmanager.Domain{Genesis: head.Hash(), ChainID: id, Sender: sender}
	dir := t.TempDir()
	chain := testChain{client.(txmanager.Chain)}
	if err = txmanager.Initialize(ctx, dir, domain, chain, view); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Second)
	m, err := txmanager.Open(dir, domain, chain, key)
	authorize := func(context.Context, txmanager.View, txmanager.Intent, *types.Transaction) (*txmanager.SpendingApproval, error) {
		return transferApproval(head.Hash(), expires), nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: id, To: &sender, Gas: params.TxGas, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(2 * params.GWei)})
	intent := txmanager.Intent{Purpose: "test-transfer", ProtocolVersion: 1, Authorization: common.Hash{2}, Messages: []common.Hash{{3}}}
	if _, err = (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, view, intent, tx, false); !errors.Is(err, context.DeadlineExceeded) || reads.Load() != 1 || signs.Load() != 0 {
		t.Fatal("expired permission during KMS initialization", reads.Load(), signs.Load(), err)
	}
	if _, err := m.Record(0); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("public key timeout reserved a signing attempt", err)
	}
	expires = time.Now().Add(time.Hour)
	if _, err = (txmanager.Submission{Manager: m, Authorize: authorize}).Submit(ctx, view, intent, tx, false); err != nil || signs.Load() != 1 {
		t.Fatal("authorized retry", err, signs.Load())
	}
}
