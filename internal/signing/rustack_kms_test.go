package signing_test

import (
	"crypto/mldsa"
	"errors"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/signing"
)

func TestRustackNativeKMS(t *testing.T) {
	endpoint := os.Getenv("METIS_RUSTACK_KMS")
	if endpoint == "" {
		t.Skip("run bash tools/executor/kms.sh")
	}
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	t.Setenv("AWS_ENDPOINT_URL_KMS", endpoint)
	ctx := t.Context()
	region := config.WithRegion("us-east-1")
	creds := config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", ""))
	cfg, err := config.LoadDefaultConfig(ctx, region, creds)
	if err != nil {
		t.Fatal(err)
	}
	client := kms.NewFromConfig(cfg)
	created, err := client.CreateKey(ctx, &kms.CreateKeyInput{
		KeySpec: kmstypes.KeySpecMlDsa65, KeyUsage: kmstypes.KeyUsageTypeSignVerify,
	})
	if err != nil {
		t.Fatal(err)
	}
	arn := aws.ToString(created.KeyMetadata.Arn)
	key, err := signing.OpenNativeKMS(ctx, arn, region, creds)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, err := mldsa.NewPublicKey(mldsa.MLDSA65(), key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	digest := common.Hash{1}
	signature, err := key.SignDigest(ctx, signing.MLDSA65, digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := mldsa.Verify(publicKey, digest[:], signature, nil); err != nil {
		t.Fatal(err)
	}
	digest[0] ^= 1
	if err := mldsa.Verify(publicKey, digest[:], signature, nil); err == nil {
		t.Fatal("signature verified against a different digest")
	}
	if _, err := client.DisableKey(ctx, &kms.DisableKeyInput{KeyId: &arn}); err != nil {
		t.Fatal(err)
	}
	signature, err = key.SignDigest(ctx, signing.MLDSA65, digest)
	if len(signature) != 0 || !errors.Is(err, signing.ErrSigningRefused) {
		t.Fatalf("expected a confirmed signing refusal for a disabled key, got signature length %d, error %v", len(signature), err)
	}
}
