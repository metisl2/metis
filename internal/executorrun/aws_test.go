package executorrun

import (
	"crypto/rand"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/testrustack"
	"github.com/metisl2/metis/txmanager"
)

func TestPublicationLedgerResolvedStore(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL_S3", "https://first.example")
	db := filepath.Join(dir, "index")
	open := func(c storeConfig) error {
		_, ledger, err := c.open(t.Context(), db)
		if err != nil {
			return err
		}
		return ledger.Close()
	}
	c := storeConfig{Bucket: "proofs"}
	if err := open(c); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, region, endpoint string
	}{
		{"endpoint", "us-east-1", "https://second.example"},
		{"region", "eu-west-1", "https://first.example"},
		{"regional default", "us-east-1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AWS_REGION", tc.region)
			t.Setenv("AWS_ENDPOINT_URL_S3", tc.endpoint)
			if tc.endpoint == "" {
				t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "true")
			}
			if err := open(c); err == nil || !strings.Contains(err.Error(), "publication ledger belongs to a different store") {
				t.Fatal("changed S3 target reused publication progress", err)
			}
		})
	}
	// Explicit settings still select the original store despite a new SDK default.
	t.Setenv("AWS_ENDPOINT_URL_S3", "https://second.example")
	c.Region, c.Endpoint = "us-east-1", "https://first.example"
	if err := open(c); err != nil {
		t.Fatal(err)
	}
}

func TestAWSDefaultCredentials(t *testing.T) {
	endpoint := testrustack.Configure(t)
	const kmsRegion, s3Region = "ap-south-1", "eu-west-1"
	keyARN, sender := testrustack.CreateEthereumKey(t, testrustack.KMS(t, kmsRegion))
	keyID, err := arn.Parse(keyARN)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadDefaultConfig(t.Context(), config.WithRegion(s3Region))
	if err != nil {
		t.Fatal(err)
	}
	suffix := strings.ToLower(rand.Text())
	bucket := "credentials-" + suffix
	store := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = &endpoint
		o.UsePathStyle = true
	})
	if _, err := store.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}

	for _, source := range []string{"environment", "profile"} {
		t.Run(source, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_WEB_IDENTITY_TOKEN_FILE"} {
				t.Setenv(name, "")
			}
			t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
			file := filepath.Join(dir, "credentials")
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", file)
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
			const access = "fixture-access"
			const token = "fixture-session"
			if source == "environment" {
				t.Setenv("AWS_ACCESS_KEY_ID", access)
				t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-secret")
				t.Setenv("AWS_SESSION_TOKEN", token)
			} else {
				if err := os.WriteFile(file, []byte("[operator]\naws_access_key_id="+access+"\naws_secret_access_key=fixture-secret\naws_session_token="+token+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("AWS_PROFILE", "operator")
			}
			const denial = "worker cannot read KMS key"
			var deny atomic.Bool
			proxy := testrustack.Observe(t, endpoint, func(r *http.Request) {
				service, region := "s3", s3Region
				if strings.HasPrefix(r.Header.Get("X-Amz-Target"), "TrentService.") {
					service, region = "kms", keyID.Region
				}
				auth := r.Header.Get("Authorization")
				if !strings.Contains(auth, "Credential="+access+"/") || !strings.Contains(auth, "/"+region+"/"+service+"/aws4_request") || r.Header.Get("X-Amz-Security-Token") != token {
					t.Errorf("%s request used unexpected credentials or region", service)
				}
			})
			proxy.ModifyResponse = func(r *http.Response) error {
				if deny.Load() {
					return testrustack.DenyGetPublicKey(r, denial)
				}
				return nil
			}
			server := httptest.NewServer(proxy)
			t.Cleanup(server.Close)
			t.Setenv("AWS_ENDPOINT_URL_KMS", server.URL)
			t.Setenv("AWS_REGION", "us-west-2")
			key := signing.WorkingKey{Sender: sender, KMSKeyARN: keyARN}
			chain := big.NewInt(1)
			rules := types.LatestSignerForChainID(chain)
			tx := types.NewTx(&types.DynamicFeeTx{ChainID: chain, To: &sender})
			req := txmanager.SigningRequest{Domain: txmanager.Domain{ChainID: chain, Sender: sender, Genesis: common.Hash{1}}, IntentID: common.Hash{1}, Version: 1, KeyID: keyARN, Unsigned: tx, Digest: rules.Hash(tx)}
			signed, err := key.SignTransaction(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := types.Sender(rules, signed); err != nil || got != sender {
				t.Fatalf("KMS transaction sender = %v, error %v", got, err)
			}
			deny.Store(true)
			signed, err = key.SignTransaction(t.Context(), req)
			if api, ok := errors.AsType[smithy.APIError](err); signed != nil || !ok ||
				api.ErrorCode() != "AccessDeniedException" || api.ErrorMessage() != denial {
				t.Fatalf("worker failed to propagate GetPublicKey access denial: %v", err)
			}
			r := storeConfig{Region: s3Region, Endpoint: server.URL, Bucket: bucket}
			store, db, err := r.open(t.Context(), filepath.Join(dir, "index"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			if _, err := store.Client.HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: aws.String(store.Bucket)}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
