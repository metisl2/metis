package protocol

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// ProofKind separates a standalone signature statement from an L1 settlement statement.
type ProofKind uint8

const (
	SignatureRangeProof            ProofKind = 1
	SettlementRangeProof           ProofKind = 2
	SettlementPublicValuesBytes              = 27 * common.HashLength
	SignatureProofArtifactOverhead           = 1 + 3*common.HashLength + 2*4 + SignaturePublicValuesBytes
	MaxProofArtifactProofBytes               = 16 << 20
)

var proofArtifactDomain = crypto.Keccak256Hash([]byte("METIS_PROOF_ARTIFACT_V1"))

// ProofArtifact is the public delivery envelope. Task ownership and verification
// status are local metadata. FormatID identifies the public proof wrapper.
type ProofArtifact struct {
	Kind                                ProofKind
	ProgramID, VerifyingKeyID, FormatID common.Hash
	PublicValues                        []byte `ssz-max:"864"`
	Proof                               []byte `ssz-max:"16777216"`
}

// ID checks the envelope and returns its content address. Consumers must also
// verify the cryptographic proof against independently derived public inputs.
func (a *ProofArtifact) ID() (common.Hash, error) {
	if a.ProgramID == (common.Hash{}) || a.VerifyingKeyID == (common.Hash{}) || a.FormatID == (common.Hash{}) || len(a.Proof) == 0 || len(a.Proof) > MaxProofArtifactProofBytes {
		return common.Hash{}, errors.New("invalid proof artifact envelope")
	}
	switch a.Kind {
	case SignatureRangeProof:
		if _, err := ParseSignaturePublicValues(a.PublicValues); err != nil {
			return common.Hash{}, err
		}
	case SettlementRangeProof:
		if len(a.PublicValues) != SettlementPublicValuesBytes {
			return common.Hash{}, errors.New("incorrect settlement journal length")
		}
	default:
		return common.Hash{}, errors.New("unknown proof artifact kind")
	}
	raw, err := MarshalSSZ(a)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(proofArtifactDomain[:], raw), nil
}

// SignatureProofVerifier is supplied with a locally approved program, VK and
// proof format. The caller independently derives the journal from historical state.
type SignatureProofVerifier interface {
	Verify(context.Context, SignaturePublicValues, *ProofArtifact) error
}
