package protocol

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	KeyRevealCommitmentBytes    = 8 + 2 + 2*common.HashLength
	KeyRevealSidecarHeaderBytes = KeyRevealCommitmentBytes + 2*4
	MaxKeyRevealSidecarBytes    = KeyRevealSidecarHeaderBytes + MaxKeyPublicBytes + MaxKeyProofBytes
)

// KeyRevealCommitment binds the detached public key and PoP in 74 bytes.
type KeyRevealCommitment struct {
	Sequence      uint64
	Algorithm     uint16
	KeyID         Hash
	PoPCommitment Hash
}

func CompareKeyRevealCommitments(a, b KeyRevealCommitment) int {
	if order := cmp.Compare(a.Sequence, b.Sequence); order != 0 {
		return order
	}
	if order := cmp.Compare(a.Algorithm, b.Algorithm); order != 0 {
		return order
	}
	if order := bytes.Compare(a.KeyID[:], b.KeyID[:]); order != 0 {
		return order
	}
	return bytes.Compare(a.PoPCommitment[:], b.PoPCommitment[:])
}

// KeyRevealSidecar carries exact off-chain preimages. A missing sidecar is
// represented by an absent value, independently of an empty byte list.
type KeyRevealSidecar struct {
	Reveal    KeyRevealCommitment
	PublicKey []byte `ssz-max:"8192"`
	Proof     []byte `ssz-max:"65536"`
}

func (s KeyRevealSidecar) Equal(other KeyRevealSidecar) bool {
	return s.Reveal == other.Reveal && bytes.Equal(s.PublicKey, other.PublicKey) && bytes.Equal(s.Proof, other.Proof)
}

func NewKeyRevealSidecar(network NetworkInstanceID, sequence uint64, algorithm uint16, publicKey, proof []byte) (KeyRevealSidecar, error) {
	if len(publicKey) > MaxKeyPublicBytes {
		return KeyRevealSidecar{}, ErrKeyRevealUnavailable
	}
	pop, err := KeyRevealPoPCommitment(proof)
	if err != nil {
		return KeyRevealSidecar{}, err
	}
	return KeyRevealSidecar{
		Reveal:    KeyRevealCommitment{sequence, algorithm, ConsensusKeyID(network, algorithm, publicKey), pop},
		PublicKey: publicKey, Proof: proof,
	}, nil
}

func (s *KeyRevealSidecar) matchesKey(network NetworkInstanceID) bool {
	return s != nil && len(s.PublicKey) <= MaxKeyPublicBytes && len(s.Proof) <= MaxKeyProofBytes &&
		ConsensusKeyID(network, s.Reveal.Algorithm, s.PublicKey) == s.Reveal.KeyID
}

// MatchPreimages is used at transport boundaries, independently of policy or
// request authorization. Both preimages must match the advertised bytes.
func (s *KeyRevealSidecar) MatchPreimages(network NetworkInstanceID) bool {
	if !s.matchesKey(network) {
		return false
	}
	commitment, err := KeyRevealPoPCommitment(s.Proof)
	return err == nil && commitment == s.Reveal.PoPCommitment
}

type KeyRevealOutcome uint8

const (
	KeyRevealValid KeyRevealOutcome = iota + 1
	KeyRevealInvalidPublicKey
	KeyRevealInvalidPoP
)

type KeyRevealFaultStage uint8

const (
	KeyRevealFaultSequence KeyRevealFaultStage = iota + 1
	KeyRevealFaultCursor
	KeyRevealFaultStatus
	KeyRevealFaultKeyID
	KeyRevealFaultAlgorithm
	KeyRevealFaultPublicKey
	KeyRevealFaultPoP
)

type KeyRevealFaultLocator struct {
	Index uint8
	Stage KeyRevealFaultStage
}

const (
	InvalidCandidateSSZPredicate       uint8 = 1
	InvalidExecutionHashPredicate      uint8 = 2
	InvalidKeyRevealPredicate          uint8 = 3
	InvalidTransactionCountPredicate   uint8 = 4
	InvalidExecutionBlockSizePredicate uint8 = 5
	InvalidTransactionPredicate        uint8 = 6
)

func (l KeyRevealFaultLocator) Valid() bool {
	return l.Index < MaxKeyRevealsPerCandidate && l.Stage >= KeyRevealFaultSequence && l.Stage <= KeyRevealFaultPoP
}

// WitnessCount includes the successful prefix. Only cryptographic failures
// require an opening for the failing commitment itself.
func (l KeyRevealFaultLocator) WitnessCount() int {
	n := int(l.Index)
	if l.Stage == KeyRevealFaultPublicKey || l.Stage == KeyRevealFaultPoP {
		n++
	}
	return n
}

var ErrKeyRevealUnavailable = errors.New("key reveal preimage unavailable")

// KeyRevealPoPCommitment binds the exact received bytes, including their length.
func KeyRevealPoPCommitment(proof []byte) (Hash, error) {
	if len(proof) > MaxKeyProofBytes {
		return Hash{}, ErrKeyRevealUnavailable
	}
	domain := objectDomain("METIS_KEY_REVEAL_POP")
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], uint32(len(proof))) // #nosec G115 -- bounded above.
	return Hash(crypto.Keccak256Hash(domain[:], size[:], proof)), nil
}

// VerifyKeyRevealWitness checks the cryptographic part of the obligation. The
// caller derives digest and eligibility from the authenticated historical
// request and version. Only matching preimages can establish a negative result.
func (p SignaturePolicy) VerifyKeyRevealWitness(network NetworkInstanceID, reveal KeyRevealCommitment, digest SignDigest, sidecar *KeyRevealSidecar) (KeyRevealOutcome, error) {
	if !p.Known() {
		return 0, ErrUnknownProtocolVersion
	}
	if !p.Allows(reveal.Algorithm) {
		return 0, ErrUnsupportedSignatureAlgorithm
	}
	if !sidecar.matchesKey(network) || sidecar.Reveal != reveal {
		return 0, ErrKeyRevealUnavailable
	}
	pub, err := parseNativePublicKey(reveal.Algorithm, sidecar.PublicKey)
	if err != nil {
		return KeyRevealInvalidPublicKey, nil //nolint:nilerr // The committed public key fails deterministic decoding.
	}
	commitment, err := KeyRevealPoPCommitment(sidecar.Proof)
	if err != nil || commitment != reveal.PoPCommitment {
		return 0, ErrKeyRevealUnavailable
	}
	if err := verifyMLDSA65(pub, digest, sidecar.Proof); err != nil {
		return KeyRevealInvalidPoP, nil //nolint:nilerr // The committed PoP fails deterministic verification.
	}
	return KeyRevealValid, nil
}
