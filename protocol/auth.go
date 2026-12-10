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
	Signatures         []NativeSignature  `ssz-max:"3,65536"`
	KeyRevealWitnesses []KeyRevealSidecar `ssz-max:"16"`
}

// AuthStatement is derived in source order from one canonical height.
type AuthStatement struct {
	Instance, Profile      common.Hash
	Height                 uint64
	ParentID, ParentRoot   common.Hash
	Attempt, RecoveryRound uint64
	Purpose                SigningPurpose
	Entity                 uint64 // zero for validator
	KeyID, ObjectID        Hash
	Digest                 SignDigest
}

func (r *ReplayRecord) AuthStatements(domain BlockIDDomain) ([]AuthStatement, error) {
	o := &r.Open
	base := AuthStatement{Instance: o.Instance, Profile: o.ProtocolProfile, Height: o.Height, ParentID: o.Parent.BlockID, ParentRoot: o.Parent.ConsensusRoot, Attempt: o.Attempt, KeyID: o.ValidatorKeyID}
	list := make([]AuthStatement, 0, BaseReplaySignatureCount+1)
	add := func(p SigningPurpose, entity uint64, key, id Hash, root common.Hash, round uint64) {
		statement := base
		statement.Purpose, statement.Entity, statement.KeyID, statement.ObjectID, statement.RecoveryRound = p, entity, key, id, round
		statement.Digest = DeriveSignDigest(HeaderRoot(root), BlockSigningDomain(objectDomain(p.String())))
		list = append(list, statement)
	}
	b := &r.Winner.Bid
	root, err := HashTreeRoot(b)
	if err != nil {
		return nil, err
	}
	add(BidSigning, b.SequencerIndex, b.SequencerKeyID, Hash(domainID("METIS_BID_ID", root[:])), root, 0)
	round := r.Body.DecisionRecoveryRound
	notice, _, err := r.Body.Evidence()
	if err != nil {
		return nil, err
	}
	if notice != nil {
		root, err = HashTreeRoot(notice)
		if err != nil {
			return nil, err
		}
		id := hashRootWithDomain(Hash(root), objectDomain("METIS_RECOVERY_NOTICE_ID"))
		add(NoticeSigning, 0, o.ValidatorKeyID, id, root, round)
	}
	root, err = HashTreeRoot(&r.Header)
	if err != nil {
		return nil, err
	}
	add(ResultSigning, 0, o.ValidatorKeyID, Hash(DeriveBlockID(HeaderRoot(root), domain)), root, round)
	return list, nil
}

// RawSignatures follows AuthStatements, including the winning bid exactly once.
func (r *Record) RawSignatures() []NativeSignature {
	signatures := []NativeSignature{r.Winner.Signature}
	if n := r.Body.Recovery.ActualRecoveryNotice; n != nil {
		signatures = append(signatures, NativeSignature(n.OriginalHeightValidatorSignature))
	}
	return append(signatures, r.Signature)
}

// WithWitnesses reconstructs a signed archive carrier for native verification.
func (r *ReplayRecord) WithWitnesses(sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) (*Record, error) {
	expected := BaseReplaySignatureCount
	b := r.Body
	if b.DecisionRecoveryRound > 0 {
		expected++
	}
	if len(sigs) != expected || len(keys) != ArchiveSignerKeyCount {
		return nil, errors.New("incomplete native signature witness")
	}
	out := &Record{
		Open:          r.Open,
		Winner:        SignedBid{Bid: r.Winner.Bid, Descriptor: r.Winner.Descriptor, Signature: sigs[0]},
		Selection:     r.Selection,
		OriginalInput: r.OriginalInput, Header: r.Header, Signature: sigs[len(sigs)-1],
		SignerKeys: keys, KeyRevealWitnesses: reveals,
	}
	out.Body = ResultBody{OpenRoot: b.OpenRoot, SelectionRoot: b.SelectionRoot, Payload: b.Payload, ExecutionHash: b.ExecutionHash, Predicate: b.Predicate}
	notice, fault, err := b.Evidence()
	if err != nil {
		return nil, err
	}
	out.Body.Recovery.KeyRevealFault = fault
	if notice != nil {
		out.Body.Recovery.DecisionRecoveryRound = b.DecisionRecoveryRound
		out.Body.Recovery.ActualRecoveryNotice = &SignedRecoveryNotice{*notice, sigs[len(sigs)-2]}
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
