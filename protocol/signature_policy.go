package protocol

import (
	"crypto/mldsa"
	_ "embed"
	"encoding/json"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
)

var (
	ErrUnknownSignatureProfile       = errors.New("unknown native signature profile")
	ErrUnsupportedSignatureAlgorithm = errors.New("unsupported native signature algorithm")
)

//go:embed signature-policy.json
var signaturePolicyJSON []byte

var signatureRegistry struct {
	Algorithms map[uint16]struct {
		PublicKeyBytes, SignatureBytes, ProofOfPossessionBytes int
	}
	Profiles map[common.Hash][]uint16
}

func init() {
	if err := json.Unmarshal(signaturePolicyJSON, &signatureRegistry); err != nil {
		panic(err)
	}
	entry := signatureRegistry.Algorithms[MLDSA65Algorithm]
	if entry.PublicKeyBytes != mldsa.MLDSA65PublicKeySize || entry.SignatureBytes != mldsa.MLDSA65SignatureSize || entry.ProofOfPossessionBytes != entry.SignatureBytes {
		panic("ML-DSA-65 implementation differs from signature policy")
	}
	for _, algorithms := range signatureRegistry.Profiles {
		for _, id := range algorithms {
			if id != MLDSA65Algorithm {
				panic("signature policy names an unimplemented algorithm")
			}
		}
	}
}

// PublicKeySize returns the canonical opening length for a registered algorithm.
func PublicKeySize(algorithm uint16) int {
	return signatureRegistry.Algorithms[algorithm].PublicKeyBytes
}

// SignaturePolicy is selected by a trusted Protocol Profile ID.
type SignaturePolicy struct{ algorithms []uint16 }

func SignaturePolicyFor(profile common.Hash) SignaturePolicy {
	return SignaturePolicy{signatureRegistry.Profiles[profile]}
}

func (p SignaturePolicy) Known() bool { return p.algorithms != nil }

func (p SignaturePolicy) Allows(algorithm uint16) bool {
	return slices.Contains(p.algorithms, algorithm)
}

// Validate ensures unknown profiles and disabled or malformed public keys are
// rejected before signing or admitting work.
func (p SignaturePolicy) Validate(key SigningKey) error {
	if !p.Known() {
		return ErrUnknownSignatureProfile
	}
	if !p.Allows(key.Algorithm) {
		return ErrUnsupportedSignatureAlgorithm
	}
	if len(key.PublicKey) != PublicKeySize(key.Algorithm) {
		return errors.New("incorrect native public key length")
	}
	return nil
}
