package signing_test

import (
	"crypto/mldsa"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/testrustack"
)

func TestRustackNativeKMS(t *testing.T) {
	testrustack.Configure(t)
	ctx := t.Context()
	client := testrustack.KMS(t, testrustack.Region)
	arn, publicKey := testrustack.CreateNativeKey(t, client)
	key, err := signing.OpenNativeKMS(ctx, arn)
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
