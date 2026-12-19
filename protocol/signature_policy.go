package protocol

import (
	"crypto/mldsa"
	"errors"
	"slices"
)

var (
	ErrUnknownProtocolVersion        = errors.New("unknown protocol version")
	ErrUnsupportedSignatureAlgorithm = errors.New("unsupported native signature algorithm")
)

// PublicKeySize returns the canonical opening length for a registered algorithm.
func PublicKeySize(algorithm uint16) int {
	if algorithm == MLDSA65Algorithm {
		return mldsa.MLDSA65PublicKeySize
	}
	return 0
}

// SignaturePolicy is selected by a trusted protocol version.
type SignaturePolicy struct{ algorithms []uint16 }

func SignaturePolicyFor(v ProtocolVersion) SignaturePolicy {
	if v != ProtocolV1 {
		return SignaturePolicy{}
	}
	return SignaturePolicy{[]uint16{MLDSA65Algorithm}}
}

// EnrollmentPolicyFor governs new bindings at inclusion, independently of active roles.
func EnrollmentPolicyFor(v ProtocolVersion) SignaturePolicy {
	if v != ProtocolV1 {
		return SignaturePolicy{}
	}
	return SignaturePolicy{[]uint16{MLDSA65Algorithm}}
}

// ImplementedAlgorithms permits cryptographic checks at the transport and
// storage boundaries. Active signing and enrollment also require a real Open.
func ImplementedAlgorithms() SignaturePolicy { return SignaturePolicy{[]uint16{MLDSA65Algorithm}} }

// ResolveHistoricalKey opens an authenticated KeyID without inferring the
// algorithm from the current fork or trusting the peer's algorithm hint.
func ResolveHistoricalKey(network NetworkInstanceID, id Hash, get func(KeyRecord) ([]byte, error)) (SigningKey, error) {
	for _, algorithm := range ImplementedAlgorithms().algorithms {
		if key, err := (KeyRecord{Algorithm: algorithm, KeyID: id}).Resolve(network, get); err == nil {
			return key, nil
		}
	}
	return SigningKey{}, ErrPublicKeyUnavailable
}

func (p SignaturePolicy) Known() bool { return p.algorithms != nil }

func (p SignaturePolicy) Allows(algorithm uint16) bool {
	return slices.Contains(p.algorithms, algorithm)
}

// Validate ensures unknown versions and disabled or malformed public keys are
// rejected before signing or admitting work.
func (p SignaturePolicy) Validate(key SigningKey) error {
	if !p.Known() {
		return ErrUnknownProtocolVersion
	}
	if !p.Allows(key.Algorithm) {
		return ErrUnsupportedSignatureAlgorithm
	}
	if len(key.PublicKey) != PublicKeySize(key.Algorithm) {
		return errors.New("incorrect native public key length")
	}
	return nil
}

// NoNewBindings leaves existing signing roles unchanged during retirement.
func NoNewBindings() SignaturePolicy { return SignaturePolicy{[]uint16{}} }
