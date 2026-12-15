package signing

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/asn1"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Native duties without an auction cutoff still need a bounded remote call.
const nativeKMSSignTimeout = 3 * time.Second

// KMS binds the requested signing algorithm to an immutable KMS key.
type KMS struct {
	address    common.Address
	client     *kms.Client
	keyARN     string
	publicKey  []byte
	algorithms algorithms
}

func OpenKMS(ctx context.Context, keyARN string, sender common.Address, options ...func(*config.LoadOptions) error) (*KMS, error) {
	const awsAlgorithm = kmstypes.SigningAlgorithmSpecEcdsaSha256
	key, publicKey, err := openKMS(ctx, keyARN, kmstypes.KeySpecEccSecgP256k1, awsAlgorithm, options...)
	if err != nil {
		return nil, err
	}
	var spki struct {
		Algorithm struct{ Type, Curve asn1.ObjectIdentifier }
		Key       asn1.BitString
	}
	rest, err := asn1.Unmarshal(publicKey, &spki)
	if err != nil || len(rest) != 0 || !spki.Algorithm.Type.Equal(asn1.ObjectIdentifier{1, 2, 840, 10045, 2, 1}) || !spki.Algorithm.Curve.Equal(asn1.ObjectIdentifier{1, 3, 132, 0, 10}) || spki.Key.BitLength != (1+2*common.HashLength)*8 {
		return nil, errors.New("invalid secp256k1 subject public key")
	}
	parsed, err := crypto.UnmarshalPubkey(spki.Key.Bytes)
	if err != nil || crypto.PubkeyToAddress(*parsed) != sender {
		return nil, errors.New("KMS public key does not match configured sender")
	}
	key.address = sender
	key.publicKey = crypto.CompressPubkey(parsed)
	key.algorithms = algorithms{Secp256k1: func(ctx context.Context, hash common.Hash) ([]byte, error) {
		// Each Sign request needs its own durable attempt and permission check.
		signature, err := key.sign(ctx, hash, awsAlgorithm, kmstypes.MessageTypeDigest, func(o *kms.Options) {
			o.Retryer = aws.NopRetryer{}
		})
		if err != nil {
			return nil, err
		}
		return ethereumSignature(signature, hash, sender)
	}}
	return key, nil
}

func OpenNativeKMS(ctx context.Context, keyARN string, options ...func(*config.LoadOptions) error) (*KMS, error) {
	const awsAlgorithm = kmstypes.SigningAlgorithmSpecMlDsaShake256
	key, publicKey, err := openKMS(ctx, keyARN, kmstypes.KeySpecMlDsa65, awsAlgorithm, options...)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParsePKIXPublicKey(publicKey)
	if err != nil {
		return nil, fmt.Errorf("invalid KMS subject public key: %w", err)
	}
	native, ok := parsed.(*mldsa.PublicKey)
	if !ok || native.Parameters() != mldsa.MLDSA65() {
		return nil, errors.New("expected an ML-DSA-65 KMS public key")
	}
	canonical, err := x509.MarshalPKIXPublicKey(native)
	if err != nil || !bytes.Equal(canonical, publicKey) {
		return nil, errors.New("noncanonical ML-DSA-65 subject public key")
	}
	key.publicKey = native.Bytes()
	key.algorithms = algorithms{MLDSA65: func(ctx context.Context, hash common.Hash) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, nativeKMSSignTimeout)
		defer cancel()
		signature, err := key.sign(ctx, hash, awsAlgorithm, kmstypes.MessageTypeRaw, nativeSignOptions)
		if err != nil {
			return nil, classifyNativeSignError(err)
		}
		if err := mldsa.Verify(native, hash[:], signature, nil); err != nil {
			return nil, fmt.Errorf("invalid ML-DSA-65 KMS signature: %w", err)
		}
		return signature, nil
	}}
	return key, nil
}

func nativeSignOptions(o *kms.Options) {
	o.Retryer = aws.NopRetryer{}
	if provider := o.Credentials; provider != nil {
		// A credentials provider failure happens before the Sign HTTP request.
		o.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			credentials, err := provider.Retrieve(ctx)
			if err != nil {
				err = errors.Join(ErrSigningRefused, err)
			}
			return credentials, err
		})
	}
}

func classifyNativeSignError(err error) error {
	response, ok := errors.AsType[*smithyhttp.ResponseError](err)
	if !ok || response.HTTPStatusCode() < http.StatusBadRequest || response.HTTPStatusCode() >= http.StatusInternalServerError {
		return err
	}
	if api, ok := errors.AsType[smithy.APIError](err); ok {
		switch api.ErrorCode() {
		case "AccessDeniedException", "NotAuthorized", "ExpiredTokenException", "IncompleteSignature", "UnrecognizedClientException",
			"DisabledException", "InvalidKeyUsageException", "KMSInvalidStateException", "NotFoundException", "ThrottlingException":
			return errors.Join(ErrSigningRefused, err)
		}
	}
	return err
}

// openKMS authenticates metadata common to both KMS adapters before they
// interpret the algorithm-specific SubjectPublicKeyInfo.
func openKMS(ctx context.Context, keyARN string, spec kmstypes.KeySpec, alg kmstypes.SigningAlgorithmSpec, options ...func(*config.LoadOptions) error) (*KMS, []byte, error) {
	id, err := arn.Parse(keyARN)
	resource, isKey := strings.CutPrefix(id.Resource, "key/")
	if err != nil || id.Region == "" || id.AccountID == "" || id.Service != "kms" || !isKey || resource == "" {
		return nil, nil, errors.New("expected an immutable KMS key ARN")
	}
	cfg, err := config.LoadDefaultConfig(ctx, append(slices.Clone(options), config.WithRegion(id.Region))...)
	if err != nil {
		return nil, nil, err
	}
	client := newKMSClient(cfg)
	pub, err := client.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: aws.String(keyARN)})
	if err != nil {
		return nil, nil, err
	}
	if aws.ToString(pub.KeyId) != keyARN || pub.KeyUsage != kmstypes.KeyUsageTypeSignVerify ||
		pub.KeySpec != spec || !slices.Contains(pub.SigningAlgorithms, alg) {
		return nil, nil, errors.New("KMS key metadata differs from signing profile")
	}
	return &KMS{client: client, keyARN: keyARN}, pub.PublicKey, nil
}

func newKMSClient(cfg aws.Config) *kms.Client {
	return kms.NewFromConfig(cfg, func(o *kms.Options) {
		client := o.HTTPClient
		o.HTTPClient = smithyhttp.ClientDoFunc(func(r *http.Request) (*http.Response, error) {
			// Smithy closes the request body when response headers arrive.
			// Its closed WriteTo returns io.EOF, which net/http treats as a
			// write failure if it is still checking for excess request bytes.
			// Expose only Read and Close so io.Copy handles EOF normally.
			if r.Body != nil && r.Body != http.NoBody {
				r.Body = struct{ io.ReadCloser }{r.Body}
			}
			return client.Do(r)
		})
	})
}

func (k *KMS) SupportedAlgorithms() []Algorithm { return k.algorithms.supported() }
func (k *KMS) PublicKey() []byte                { return bytes.Clone(k.publicKey) }
func (k *KMS) Deterministic() bool              { return false }
func (k *KMS) KeyID() string                    { return k.keyARN }
func (k *KMS) SignDigest(ctx context.Context, algorithm Algorithm, digest common.Hash) ([]byte, error) {
	return k.algorithms.sign(ctx, algorithm, digest)
}

func (k *KMS) sign(ctx context.Context, digest common.Hash, algorithm kmstypes.SigningAlgorithmSpec, message kmstypes.MessageType, opts ...func(*kms.Options)) ([]byte, error) {
	result, err := k.client.Sign(ctx, &kms.SignInput{
		KeyId: aws.String(k.keyARN), Message: digest[:], MessageType: message, SigningAlgorithm: algorithm,
	}, opts...)
	if err != nil {
		return nil, err
	}
	if aws.ToString(result.KeyId) != k.keyARN || result.SigningAlgorithm != algorithm {
		return nil, errors.New("unexpected KMS signing key or algorithm")
	}
	return result.Signature, nil
}

func ethereumSignature(der []byte, digest common.Hash, addr common.Address) ([]byte, error) {
	var rs struct{ R, S *big.Int }
	rest, err := asn1.Unmarshal(der, &rs)
	if err != nil || len(rest) != 0 || rs.R == nil || rs.S == nil || !crypto.ValidateSignatureValues(0, rs.R, rs.S, false) {
		return nil, errors.New("invalid KMS signature")
	}
	canonical, err := asn1.Marshal(rs)
	if err != nil || !bytes.Equal(der, canonical) {
		return nil, errors.New("noncanonical DER signature")
	}
	if !crypto.ValidateSignatureValues(0, rs.R, rs.S, true) {
		rs.S.Sub(crypto.S256().Params().N, rs.S)
	}
	sig := make([]byte, crypto.SignatureLength)
	rs.R.FillBytes(sig[:32])
	rs.S.FillBytes(sig[32:64])
	for parity := range byte(2) {
		sig[crypto.RecoveryIDOffset] = parity
		key, err := crypto.SigToPub(digest[:], sig)
		if err == nil && crypto.PubkeyToAddress(*key) == addr {
			return sig, nil
		}
	}
	return nil, errors.New("KMS signature does not recover configured sender")
}
