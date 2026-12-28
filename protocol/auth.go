package protocol

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// MaxReplaySignatures bounds the historical role signatures before PoPs.
const MaxReplaySignatures = 2

func productionSignatureCount(v *ValidatorBuild) int {
	if v != nil {
		return 1
	}
	return MaxReplaySignatures
}

func (r ResultBody) SignatureCount() int {
	if _, ok := r.ValidatorBuild(); ok {
		return 1
	}
	return MaxReplaySignatures
}

func (r *Record) SignatureCount() int { return productionSignatureCount(r.Validator) }

// ValidateSignerKeys binds the detached Bid and Validator openings to their
// authenticated historical role records. The signature verifier checks the
// encoding and verifies each signature under the selected opening.
func (r *Record) ValidateSignerKeys(network NetworkInstanceID, bidder, validator KeyRecord) error {
	if len(r.SignerKeys) != r.SignatureCount() || r.Validator == nil && r.SignerKeys[0].Record(network) != bidder || r.SignerKeys[len(r.SignerKeys)-1].Record(network) != validator {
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
	Instance             common.Hash
	Height               uint64
	ParentID, ParentRoot common.Hash
	Attempt              uint64
	Purpose              SigningPurpose
	Entity               uint64 // BidSigning carries a permanent index. ResultSigning uses zero padding.
	KeyID, ObjectID      Hash
	Digest               SignDigest
}

func (r *ReplayRecord) AuthStatements() ([]AuthStatement, error) {
	var root, winner common.Hash
	if a, ok := r.Auction(); ok {
		var err error
		root, err = HashTreeRoot(&a.Winner.Bid)
		if err != nil {
			return nil, err
		}
		winner = bidID(root)
	}
	return r.roleStatements(root, winner)
}

func (r *ReplayRecord) roleStatements(bidRoot, winner common.Hash) ([]AuthStatement, error) {
	o := r.BuildContext()
	base := AuthStatement{Instance: o.NetworkInstanceID, Height: o.Height, ParentID: o.Parent.BlockID, ParentRoot: o.Parent.ConsensusRoot, Attempt: r.Attempt(), KeyID: o.ValidatorKeyID}
	list := make([]AuthStatement, 0, r.SignatureCount())
	add := func(p SigningPurpose, entity uint64, key, id Hash, root common.Hash) {
		statement := base
		statement.Purpose, statement.Entity, statement.KeyID, statement.ObjectID = p, entity, key, id
		statement.Digest = signingDigest(HeaderRoot(root), p)
		list = append(list, statement)
	}
	if a, ok := r.Auction(); ok {
		b := &a.Winner.Bid
		add(BidSigning, b.SequencerIndex, b.SequencerKeyID, Hash(winner), bidRoot)
	}
	root, err := HashTreeRoot(&r.Header)
	if err != nil {
		return nil, err
	}
	add(ResultSigning, 0, o.ValidatorKeyID, Hash(DeriveBlockID(HeaderRoot(root))), root)
	return list, nil
}

// RawSignatures follows AuthStatements, including the winning bid exactly once.
func (r *Record) RawSignatures() []NativeSignature {
	if r.Validator != nil {
		return []NativeSignature{r.Signature}
	}
	return []NativeSignature{r.Winner.Signature, r.Signature}
}

func (r ResultBody) signed(header ResultHeader, original []byte, sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) Record {
	out := Record{Header: header, OriginalInput: original, Signature: sigs[len(sigs)-1], SignerKeys: keys, KeyRevealWitnesses: reveals}
	if a, ok := r.Auction(); ok {
		out.Open, out.Selection, out.Decision = a.Open, a.Selection, a.Decision
		out.Winner = SignedBid{a.Winner.Bid, sigs[0], a.Winner.Descriptor}
	} else {
		v, _ := r.ValidatorBuild()
		out.Validator = &v
	}
	return out
}

// WithWitnesses reconstructs a signed archive carrier for native verification.
func (r *ReplayRecord) WithWitnesses(sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) (*Record, error) {
	if r.PublicOnly() {
		return nil, ErrMissingCandidate
	}
	if r.producer == nil {
		return nil, errProduction
	}
	if len(sigs) != r.SignatureCount() || len(keys) != r.SignatureCount() {
		return nil, errors.New("incomplete native signature witness")
	}
	out := r.signed(r.Header, r.OriginalInput, sigs, keys, reveals)
	size, err := SizeSSZ(&out)
	if err != nil {
		return nil, err
	}
	if size > MaxRecordBytes {
		return nil, errors.New("oversized reconstructed record")
	}

	return &out, nil
}
