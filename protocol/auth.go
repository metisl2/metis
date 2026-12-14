package protocol

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// BaseReplaySignatureCount covers the winning Bid and Result.
const BaseReplaySignatureCount = 2

// ArchiveSignerKeyCount covers the Bid signer and the historical Validator.
const ArchiveSignerKeyCount = 2

// ValidateSignerKeys binds the detached Bid and Validator openings to their
// authenticated historical role records. The signature verifier checks the
// encoding and verifies each signature under the selected opening.
func (r *Record) ValidateSignerKeys(network NetworkInstanceID, bidder, validator KeyRecord) error {
	if len(r.SignerKeys) != ArchiveSignerKeyCount || r.SignerKeys[0].Record(network) != bidder || r.SignerKeys[1].Record(network) != validator {
		return errors.New("public key differs from authenticated role")
	}
	return nil
}

var replayRecordDomain = crypto.Keccak256Hash([]byte("METIS_REPLAY_RECORD_V1"))

// ReplayRecordHash identifies the bounded canonical SSZ bytes at a height.
func ReplayRecordHash(height uint64, raw []byte) (common.Hash, error) {
	if len(raw) == 0 || len(raw) > MaxRecordBytes {
		return common.Hash{}, errors.New("invalid replay record length")
	}
	return crypto.Keccak256Hash(replayRecordDomain[:], binary.BigEndian.AppendUint64(nil, height), binary.BigEndian.AppendUint32(nil, uint32(len(raw))), raw), nil // #nosec G115 -- bounded above.
}

type SignatureSidecar struct {
	RecordHash         common.Hash
	Signatures         []NativeSignature  `ssz-max:"2,65536"`
	KeyRevealWitnesses []KeyRevealSidecar `ssz-max:"16"`
}

// AuthStatement is derived in source order from one canonical height.
type AuthStatement struct {
	Instance, Profile    common.Hash
	Height               uint64
	ParentID, ParentRoot common.Hash
	Attempt              uint64
	Purpose              SigningPurpose
	Entity               uint64 // BidSigning carries a permanent index. ResultSigning uses zero padding.
	KeyID, ObjectID      Hash
	Digest               SignDigest
}

func (r *ReplayRecord) AuthStatements(domain BlockIDDomain) ([]AuthStatement, error) {
	o := &r.Open
	base := AuthStatement{Instance: o.Instance, Profile: o.ProtocolProfile, Height: o.Height, ParentID: o.Parent.BlockID, ParentRoot: o.Parent.ConsensusRoot, Attempt: o.Attempt, KeyID: o.ValidatorKeyID}
	list := make([]AuthStatement, 0, BaseReplaySignatureCount)
	add := func(p SigningPurpose, entity uint64, key, id Hash, root common.Hash) {
		statement := base
		statement.Purpose, statement.Entity, statement.KeyID, statement.ObjectID = p, entity, key, id
		statement.Digest = DeriveSignDigest(HeaderRoot(root), BlockSigningDomain(objectDomain(p.String())))
		list = append(list, statement)
	}
	b := &r.Winner.Bid
	root, err := HashTreeRoot(b)
	if err != nil {
		return nil, err
	}
	add(BidSigning, b.SequencerIndex, b.SequencerKeyID, Hash(domainID("METIS_BID_ID", root[:])), root)
	root, err = HashTreeRoot(&r.Header)
	if err != nil {
		return nil, err
	}
	add(ResultSigning, 0, o.ValidatorKeyID, Hash(DeriveBlockID(HeaderRoot(root), domain)), root)
	return list, nil
}

// RawSignatures follows AuthStatements, including the winning bid exactly once.
func (r *Record) RawSignatures() []NativeSignature {
	return []NativeSignature{r.Winner.Signature, r.Signature}
}

// WithWitnesses reconstructs a signed archive carrier for native verification.
func (r *ReplayRecord) WithWitnesses(sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) (*Record, error) {
	if _, err := r.Body.KeyRevealFault(); err != nil {
		return nil, err
	}
	if len(sigs) != BaseReplaySignatureCount || len(keys) != ArchiveSignerKeyCount {
		return nil, errors.New("incomplete native signature witness")
	}
	out := &Record{
		Open:          r.Open,
		Winner:        SignedBid{Bid: r.Winner.Bid, Descriptor: r.Winner.Descriptor, Signature: sigs[0]},
		Selection:     r.Selection,
		OriginalInput: r.OriginalInput, Body: r.Body, Header: r.Header, Signature: sigs[1],
		SignerKeys: keys, KeyRevealWitnesses: reveals,
	}
	size, err := SizeSSZ(out)
	if err != nil {
		return nil, err
	}
	if size > MaxRecordBytes {
		return nil, errors.New("oversized reconstructed record")
	}

	return out, nil
}
