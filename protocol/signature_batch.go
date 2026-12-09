package protocol

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// SignaturePublicValues bind a batch of native signing obligations independently
// of its carrier. Authentication requires the approved Signature program.
type SignaturePublicValues struct {
	NetworkInstanceID  common.Hash
	SourceProfileID    common.Hash
	SignatureProfileID common.Hash
	StartHeight        uint64
	EndHeight          uint64
	ParentBlockID      common.Hash
	LastBlockID        common.Hash
	AuthListCommitment common.Hash
}

const SignaturePublicValuesBytes = 6*common.HashLength + 2*8

var (
	signatureContextDomain = crypto.Keccak256Hash([]byte("METIS_SIGNATURE_CONTEXT_V1"))
	authListDomain         = crypto.Keccak256Hash([]byte("METIS_AUTH_LIST"))
)

// Bytes returns the fixed journal encoding. Heights use big endian.
func (v SignaturePublicValues) Bytes() []byte {
	out := make([]byte, 0, SignaturePublicValuesBytes)
	out = append(out, v.NetworkInstanceID[:]...)
	out = append(out, v.SourceProfileID[:]...)
	out = append(out, v.SignatureProfileID[:]...)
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
		NetworkInstanceID:  common.Hash(raw[0:32]),
		SourceProfileID:    common.Hash(raw[32:64]),
		SignatureProfileID: common.Hash(raw[64:96]),
		StartHeight:        binary.BigEndian.Uint64(raw[96:104]),
		EndHeight:          binary.BigEndian.Uint64(raw[104:112]),
		ParentBlockID:      common.Hash(raw[112:144]),
		LastBlockID:        common.Hash(raw[144:176]),
		AuthListCommitment: common.Hash(raw[176:208]),
	}
	if v.NetworkInstanceID == (common.Hash{}) || v.SourceProfileID == (common.Hash{}) ||
		v.SignatureProfileID == (common.Hash{}) || v.ParentBlockID == (common.Hash{}) ||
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
func InitialAuthListCommitment(network, sourceProfile common.Hash, start, end uint64, parent common.Hash) common.Hash {
	heights := binary.BigEndian.AppendUint64(nil, start)
	heights = binary.BigEndian.AppendUint64(heights, end)
	return crypto.Keccak256Hash(authListDomain[:], network[:], sourceProfile[:], heights, parent[:])
}

// AppendAuthHeight commits the original obligation order at one height.
func (r *ReplayRecord) AppendAuthHeight(prior common.Hash, domain BlockIDDomain) (common.Hash, error) {
	roots, err := r.AuthRoots(domain)
	if err != nil {
		return common.Hash{}, err
	}
	input := binary.BigEndian.AppendUint64(nil, r.Header.Height)
	input = append(input, byte(len(roots))) // #nosec G115 -- at most three ordinary signatures and MaxKeyRevealsPerCandidate PoPs.
	for _, root := range roots {
		input = append(input, root[:]...)
	}
	return crypto.Keccak256Hash(prior[:], input), nil
}

// AuthRoots keeps the winning Bid, optional RecoveryNotice and Result first,
// then appends the request-bound proof obligations in candidate order.
func (r *ReplayRecord) AuthRoots(domain BlockIDDomain) ([]common.Hash, error) {
	list, err := r.AuthStatements(domain)
	if err != nil {
		return nil, err
	}
	reveals, err := r.KeyRevealAuthStatements()
	if err != nil {
		return nil, err
	}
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
