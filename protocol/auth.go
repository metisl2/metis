package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"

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

type PublicRecordHash common.Hash
type NativeRecordHash common.Hash

// HashPublicRecord hashes a bounded public SSZ carrier for a frozen reference.
// It does not authenticate or decode the carrier.
func HashPublicRecord(height uint64, raw []byte) (PublicRecordHash, error) {
	hash, err := recordHash(height, raw)
	return PublicRecordHash(hash), err
}

// HashNativeRecord binds the actual unsigned transport bytes.
func HashNativeRecord(height uint64, raw []byte) (NativeRecordHash, error) {
	hash, err := recordHash(height, raw)
	return NativeRecordHash(hash), err
}

// Both carriers commit to the encoded length, with fixed-width big-endian
// fields. Only an already validated carrier may reuse its original bytes.
func replayHashFields(height uint64, size int) ([12]byte, error) {
	var fields [12]byte
	if size <= 0 || size > MaxRecordBytes {
		return fields, errors.New("invalid replay record length")
	}
	binary.BigEndian.PutUint64(fields[:8], height)
	binary.BigEndian.PutUint32(fields[8:], uint32(size)) // #nosec G115 -- bounded above.
	return fields, nil
}

func recordHash(height uint64, raw []byte) (common.Hash, error) {
	fields, err := replayHashFields(height, len(raw))
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(replayRecordDomain[:], fields[:], raw), nil
}

type replayHashWriter struct {
	state   crypto.KeccakState
	written int
}

func (w *replayHashWriter) Write(data []byte) (int, error) {
	n, err := w.state.Write(data)
	w.written += n
	return n, err
}

func (p *PublicReplay) bind(canonical []byte) error {
	if canonical != nil {
		hash, err := HashPublicRecord(p.header.Height, canonical)
		if err != nil {
			return err
		}
		p.hash = hash
		return nil
	}
	wire, err := p.wire(p.tail)
	if err != nil {
		return err
	}
	size, err := sszCodec.SizeSSZ(&wire)
	if err != nil {
		return err
	}
	fields, err := replayHashFields(p.header.Height, size)
	if err != nil {
		return err
	}
	w := replayHashWriter{state: crypto.NewKeccakState()}
	_, _ = w.state.Write(replayRecordDomain[:])
	_, _ = w.state.Write(fields[:])
	if err = sszCodec.MarshalSSZWriter(&wire, &w); err != nil {
		return err
	}
	if w.written != size {
		return errors.New("encoded replay differs from declared length")
	}
	p.hash = PublicRecordHash(w.state.Sum(nil))
	return nil
}

type SignatureSidecar struct {
	RecordHash         PublicRecordHash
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

func (r PublicReplay) AuthStatements() ([]AuthStatement, error) {
	var root, winner common.Hash
	if a, ok := r.body.Auction(); ok {
		var err error
		root, err = HashTreeRoot(&a.Winner.Bid)
		if err != nil {
			return nil, err
		}
		winner = bidID(root)
	}
	return r.roleStatements(root, winner)
}

func (r PublicReplay) roleStatements(bidRoot, winner common.Hash) ([]AuthStatement, error) {
	o := r.body.BuildContext()
	base := AuthStatement{Instance: o.NetworkInstanceID, Height: o.Height, ParentID: o.Parent.BlockID, ParentRoot: o.Parent.ConsensusRoot, Attempt: r.body.Attempt(), KeyID: o.ValidatorKeyID}
	list := make([]AuthStatement, 0, r.body.SignatureCount())
	add := func(p SigningPurpose, entity uint64, key, id Hash, root common.Hash) {
		statement := base
		statement.Purpose, statement.Entity, statement.KeyID, statement.ObjectID = p, entity, key, id
		statement.Digest = signingDigest(HeaderRoot(root), p)
		list = append(list, statement)
	}
	if a, ok := r.body.Auction(); ok {
		b := &a.Winner.Bid
		add(BidSigning, b.SequencerIndex, b.SequencerKeyID, Hash(winner), bidRoot)
	}
	root, err := HashTreeRoot(&r.header)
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

// CheckWitnesses applies the same structural and size checks as signed
// reconstruction without copying a candidate or serializing the record.
func (f NativeReplay) CheckWitnesses(sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) error {
	_, err := f.signedWire(sigs, keys, reveals)
	return err
}

// signedWire borrows the immutable candidate and the caller's witnesses.
// Signature and opening authentication belong to the source of the materials.
func (f NativeReplay) signedWire(sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) (recordSSZ, error) {
	b := f.public.body
	if b.producer == nil {
		return recordSSZ{}, errProduction
	}
	if len(sigs) != b.SignatureCount() || len(keys) != b.SignatureCount() {
		return recordSSZ{}, errors.New("incomplete native signature witness")
	}
	replay, err := f.public.wire(f.original())
	if err != nil {
		return recordSSZ{}, err
	}
	wire := recordSSZ{Replay: replay, Signatures: sigs, SignerKeys: keys, KeyRevealWitnesses: reveals}
	size, err := sszCodec.SizeSSZ(&wire)
	if err != nil {
		return recordSSZ{}, err
	}
	if size > MaxRecordBytes {
		return recordSSZ{}, errors.New("oversized reconstructed record")
	}
	return wire, nil
}

// MarshalSignedSSZ emits an owned signed carrier from checked openings.
// It uses the same role order and size checks as WithWitnesses.
func (f NativeReplay) MarshalSignedSSZ(sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) ([]byte, error) {
	wire, err := f.signedWire(sigs, keys, reveals)
	if err != nil {
		return nil, err
	}
	return sszCodec.MarshalSSZ(&wire)
}

// WithWitnesses reconstructs a mutable, independent signed record.
func (f NativeReplay) WithWitnesses(sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) (*Record, error) {
	wire, err := f.signedWire(sigs, keys, reveals)
	if err != nil {
		return nil, err
	}
	out := f.public.body.signed(f.public.header, wire.Replay.OriginalInput, sigs, keys, reveals)
	out.OriginalInput = bytes.Clone(out.OriginalInput)
	out.Signature = bytes.Clone(out.Signature)
	out.Winner.Signature = bytes.Clone(out.Winner.Signature)
	out.SignerKeys = slices.Clone(keys)
	for i, k := range keys {
		out.SignerKeys[i] = k.Clone()
	}
	out.KeyRevealWitnesses = slices.Clone(reveals)
	for i, v := range reveals {
		out.KeyRevealWitnesses[i].Proof = bytes.Clone(v.Proof)
		out.KeyRevealWitnesses[i].PublicKey = bytes.Clone(v.PublicKey)
	}
	return &out, nil
}
