package protocol

import (
	"encoding/binary"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// SignaturePublicValues bind a batch of native signing obligations independently
// of its carrier. Authentication requires the approved Signature program.
type SignaturePublicValues struct {
	NetworkInstanceID     common.Hash
	ProtocolVersion       ProtocolVersion
	SignatureProofVersion SignatureProofVersion
	StartHeight           uint64
	EndHeight             uint64
	ParentBlockID         common.Hash
	LastBlockID           common.Hash
	AuthListCommitment    common.Hash
}

const SignaturePublicValuesBytes = 4*common.HashLength + 2*4 + 2*8

var (
	signatureContextDomain = crypto.Keccak256Hash([]byte("METIS_SIGNATURE_CONTEXT_V1"))
	authListDomain         = crypto.Keccak256Hash([]byte("METIS_AUTH_LIST"))
)

// Bytes returns the fixed journal encoding. Heights use big endian.
func (v SignaturePublicValues) Bytes() []byte {
	out := make([]byte, 0, SignaturePublicValuesBytes)
	out = append(out, v.NetworkInstanceID[:]...)
	out = binary.BigEndian.AppendUint32(out, uint32(v.ProtocolVersion))
	out = binary.BigEndian.AppendUint32(out, uint32(v.SignatureProofVersion))
	out = binary.BigEndian.AppendUint64(out, v.StartHeight)
	out = binary.BigEndian.AppendUint64(out, v.EndHeight)
	out = append(out, v.ParentBlockID[:]...)
	out = append(out, v.LastBlockID[:]...)
	return append(out, v.AuthListCommitment[:]...)
}

func ParseSignaturePublicValues(raw []byte) (SignaturePublicValues, error) {
	if len(raw) != SignaturePublicValuesBytes {
		return SignaturePublicValues{}, errors.New("incorrect signature journal length")
	}
	v := SignaturePublicValues{
		NetworkInstanceID:     common.Hash(raw[0:32]),
		ProtocolVersion:       ProtocolVersion(binary.BigEndian.Uint32(raw[32:36])),
		SignatureProofVersion: SignatureProofVersion(binary.BigEndian.Uint32(raw[36:40])),
		StartHeight:           binary.BigEndian.Uint64(raw[40:48]),
		EndHeight:             binary.BigEndian.Uint64(raw[48:56]),
		ParentBlockID:         common.Hash(raw[56:88]),
		LastBlockID:           common.Hash(raw[88:120]),
		AuthListCommitment:    common.Hash(raw[120:152]),
	}
	if v.NetworkInstanceID == (common.Hash{}) || v.ProtocolVersion != ProtocolV1 ||
		v.SignatureProofVersion != SignatureProofV1 || v.ParentBlockID == (common.Hash{}) ||
		v.LastBlockID == (common.Hash{}) || v.AuthListCommitment == (common.Hash{}) ||
		v.StartHeight == 0 || v.EndHeight < v.StartHeight {
		return SignaturePublicValues{}, errors.New("invalid signature context")
	}
	return v, nil
}

func (v SignaturePublicValues) ContextID() common.Hash {
	return crypto.Keccak256Hash(signatureContextDomain[:], v.Bytes())
}

// InitialAuthListCommitment opens the native rolling obligation commitment.
func InitialAuthListCommitment(network common.Hash, version ProtocolVersion, start, end uint64, parent common.Hash) common.Hash {
	heights := binary.BigEndian.AppendUint64(nil, start)
	heights = binary.BigEndian.AppendUint64(heights, end)
	return crypto.Keccak256Hash(authListDomain[:], network[:], binary.BigEndian.AppendUint32(nil, uint32(version)), heights, parent[:])
}

// AppendAuthHeight commits the original obligation order at one height.
func (r PublicReplay) AppendAuthHeight(prior common.Hash) (common.Hash, error) {
	auth, err := r.Obligations()
	if err != nil {
		return common.Hash{}, err
	}
	return auth.Append(prior)
}

// ReplayObligations keeps the two ordered lists together so dictionary checks,
// parent linkage and the authorization fold can share one candidate opening.
type ReplayObligations struct {
	roles   []AuthStatement
	reveals []KeyRevealAuthStatement
}

func (r PublicReplay) Obligations() (ReplayObligations, error) {
	list, err := r.AuthStatements()
	if err != nil {
		return ReplayObligations{}, err
	}
	reveals, err := r.KeyRevealAuthStatements()
	return ReplayObligations{list, reveals}, err
}

func (a ReplayObligations) BlockID() common.Hash {
	return common.Hash(a.roles[len(a.roles)-1].ObjectID)
}
func (a ReplayObligations) Roles() []AuthStatement            { return slices.Clone(a.roles) }
func (a ReplayObligations) Reveals() []KeyRevealAuthStatement { return slices.Clone(a.reveals) }

func (a ReplayObligations) Append(prior common.Hash) (common.Hash, error) {
	roots, err := a.roots()
	if err != nil {
		return common.Hash{}, err
	}
	input := binary.BigEndian.AppendUint64(nil, a.roles[0].Height)
	input = append(input, byte(len(roots))) // #nosec G115 -- at most two ordinary signatures and MaxKeyRevealsPerCandidate PoPs.
	for _, root := range roots {
		input = append(input, root[:]...)
	}
	return crypto.Keccak256Hash(prior[:], input), nil
}

// AuthRoots keeps the winning Bid and Result first,
// then appends the request-bound proof obligations in candidate order.
func (r PublicReplay) AuthRoots() ([]common.Hash, error) {
	auth, err := r.Obligations()
	if err != nil {
		return nil, err
	}
	return auth.roots()
}

func (a ReplayObligations) roots() ([]common.Hash, error) {
	list, reveals := a.roles, a.reveals
	roots := make([]common.Hash, 0, len(list)+len(reveals))
	for i := range list {
		root, err := HashTreeRoot(&list[i])
		if err != nil {
			return nil, err
		}
		roots = append(roots, root)
	}
	for i := range reveals {
		root, err := HashTreeRoot(&reveals[i])
		if err != nil {
			return nil, err
		}
		roots = append(roots, root)
	}
	return roots, nil
}
