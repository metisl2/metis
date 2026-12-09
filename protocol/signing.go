package protocol

import (
	"crypto/mldsa"
	"errors"
	"fmt"
)

var ErrInvalidSignatureValues = errors.New("invalid signature values")

const MaxNativeSignatureBytes = 65536

type NativeSignature []byte

// VerifyDigest checks the applicable historical policy before interpreting signature bytes.
func (p SignaturePolicy) VerifyDigest(digest SignDigest, signature []byte, key SigningKey) error {
	if err := p.Validate(key); err != nil {
		return err
	}
	pub, err := parseNativePublicKey(key.Algorithm, key.PublicKey)
	if err != nil {
		return errors.Join(ErrInvalidSignatureValues, err)
	}
	return verifyMLDSA65(pub, digest, signature)
}

func parseNativePublicKey(algorithm uint16, publicKey []byte) (*mldsa.PublicKey, error) {
	if algorithm != MLDSA65Algorithm {
		return nil, ErrUnsupportedSignatureAlgorithm
	}
	return mldsa.NewPublicKey(mldsa.MLDSA65(), publicKey)
}

func verifyMLDSA65(pub *mldsa.PublicKey, digest SignDigest, signature []byte) error {
	if len(signature) != mldsa.MLDSA65SignatureSize {
		return errors.Join(ErrInvalidSignatureValues, errors.New("incorrect ML-DSA-65 signature length"))
	}
	// Pure FIPS 204 over the exact protocol digest with empty context.
	if err := mldsa.Verify(pub, digest[:], signature, nil); err != nil {
		return errors.Join(ErrInvalidSignatureValues, err)
	}
	return nil
}

type SigningPurpose uint8

const (
	OpenSigning SigningPurpose = iota + 1
	BidSigning
	SelectionSigning
	ResultSigning
	NoticeSigning
	KeyRevealPoPSigning
)

var signingDomains = [...]string{"", "METIS_OPEN_SIGN", "METIS_BID_SIGN", "METIS_SELECTION_SIGN", "METIS_BLOCK_SIGN", "METIS_RECOVERY_NOTICE_SIGN"}

func (p SigningPurpose) String() string {
	if p == KeyRevealPoPSigning {
		return "METIS_OPERATOR_POP"
	}
	if p == 0 || int(p) >= len(signingDomains) {
		return fmt.Sprintf("SigningPurpose(%d)", uint8(p))
	}
	return signingDomains[p]
}

func SigningDigest[T any](p SigningPurpose, value *T) (SignDigest, error) {
	if p == 0 || int(p) >= len(signingDomains) {
		return SignDigest{}, fmt.Errorf("invalid signing purpose %d", p)
	}
	r, err := HashTreeRoot(value)
	if err != nil {
		return SignDigest{}, err
	}
	return DeriveSignDigest(HeaderRoot(r), BlockSigningDomain(objectDomain(p.String()))), nil
}

func VerifySignature[T any](policy SignaturePolicy, p SigningPurpose, value *T, sig NativeSignature, key SigningKey) error {
	d, err := SigningDigest(p, value)
	if err != nil {
		return err
	}
	if err := policy.VerifyDigest(d, sig, key); err != nil {
		if errors.Is(err, ErrInvalidSignatureValues) {
			err = ErrInvalidSignatureValues
		}
		return fmt.Errorf("%s: %w", p, err)
	}
	return nil
}
