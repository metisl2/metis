package protocol

import (
	"crypto/mldsa"
	"errors"
	"fmt"
)

var ErrInvalidSignatureValues = errors.New("invalid signature values")

type NativePublicKey [mldsa.MLDSA65PublicKeySize]byte
type NativeSignature [mldsa.MLDSA65SignatureSize]byte

// The signed message is the domain-separated 32-byte protocol digest. Pure
// ML-DSA uses the empty FIPS 204 context for this source signature profile.
func VerifyNativeDigest(digest, signature, key []byte) error {
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), key)
	if err != nil {
		return err
	}
	if err = mldsa.Verify(pub, digest, signature, nil); err != nil {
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
)

var signingDomains = [...]string{"", "METIS_OPEN_SIGN", "METIS_BID_SIGN", "METIS_SELECTION_SIGN", "METIS_BLOCK_SIGN", "METIS_RECOVERY_NOTICE_SIGN"}

func (p SigningPurpose) String() string {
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

func VerifySignature[T any](p SigningPurpose, value *T, sig NativeSignature, key []byte) error {
	d, err := SigningDigest(p, value)
	if err != nil {
		return err
	}
	if err := VerifyNativeDigest(d[:], sig[:], key); err != nil {
		return fmt.Errorf("%s: %w", p, ErrInvalidSignatureValues)
	}
	return nil
}
