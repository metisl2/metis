// Package testrustack provisions AWS resources in the Rustack test service.
package testrustack

import (
	"crypto/mldsa"
	"crypto/x509"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const Region = "us-east-1"

func Configure(t testing.TB) string {
	t.Helper()
	endpoint := os.Getenv("METIS_RUSTACK_KMS")
	if endpoint == "" {
		t.Skip("run bash tools/executor/kms.sh")
	}
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	t.Setenv("AWS_ENDPOINT_URL_KMS", endpoint)
	t.Setenv("AWS_ENDPOINT_URL_STS", endpoint)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	return endpoint
}

func KMS(t testing.TB, region string) *kms.Client {
	t.Helper()
	cfg, err := config.LoadDefaultConfig(t.Context(), config.WithRegion(region))
	if err != nil {
		t.Fatal(err)
	}
	return kms.NewFromConfig(cfg)
}

func CreateKey(t testing.TB, client *kms.Client, spec kmstypes.KeySpec) (string, []byte) {
	t.Helper()
	created, err := client.CreateKey(t.Context(), &kms.CreateKeyInput{KeySpec: spec, KeyUsage: kmstypes.KeyUsageTypeSignVerify})
	if err != nil {
		t.Fatal(err)
	}
	keyARN := aws.ToString(created.KeyMetadata.Arn)
	key, err := client.GetPublicKey(t.Context(), &kms.GetPublicKeyInput{KeyId: &keyARN})
	if err != nil {
		t.Fatal(err)
	}
	return keyARN, key.PublicKey
}

func CreateNativeKey(t testing.TB, client *kms.Client) (string, *mldsa.PublicKey) {
	t.Helper()
	arn, spki := CreateKey(t, client, kmstypes.KeySpecMlDsa65)
	parsed, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		t.Fatal(err)
	}
	key, ok := parsed.(*mldsa.PublicKey)
	if !ok || key.Parameters() != mldsa.MLDSA65() {
		t.Fatal("Rustack returned a key other than ML-DSA-65")
	}
	return arn, key
}

func CreateEthereumKey(t testing.TB, client *kms.Client) (string, common.Address) {
	t.Helper()
	arn, spki := CreateKey(t, client, kmstypes.KeySpecEccSecgP256k1)
	const uncompressedPublicKeySize = 65
	if len(spki) < uncompressedPublicKeySize {
		t.Fatal("Rustack returned a truncated secp256k1 key")
	}
	key, err := crypto.UnmarshalPubkey(spki[len(spki)-uncompressedPublicKeySize:])
	if err != nil {
		t.Fatal(err)
	}
	return arn, crypto.PubkeyToAddress(*key)
}
