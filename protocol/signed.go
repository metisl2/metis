package protocol

import (
	"bytes"
	"errors"
	"slices"
)

// SignedRecord holds one immutable representation. Decoding the outer
// message does not inspect the delivery or authenticate its signatures.
// Open returns the same representation with its replay projection attached.
type SignedRecord struct {
	record Record
	native NativeReplay
}

// SnapshotSignedRecord detaches all mutable fields supplied by an external
// caller. As with a decoded envelope, the opening and roles remain unchecked.
func SnapshotSignedRecord(r *Record) SignedRecord {
	s := SignedRecord{record: *r}
	return SignedRecord{record: *s.Record()}
}

func DecodeSignedRecord(wire []byte) (SignedRecord, error) {
	r, err := DecodeRecord(wire)
	if err != nil {
		return SignedRecord{}, err
	}
	return SignedRecord{record: *r}, nil
}

// ResultMaterials is the pre-response journal format. The final signature
// is stored independently in the signing slot.
type ResultMaterials struct {
	Recovery DeliveryRecovery
	Record   Record
}

func (s SignedRecord) MarshalResult(recovery DeliveryRecovery) ([]byte, error) {
	// Use the wire fields directly. Embedding Record invokes its custom
	// serializer and appends a full temporary record to the outer buffer.
	wire, err := s.record.wire()
	if err != nil {
		return nil, err
	}
	return MarshalSSZ(&struct {
		Recovery DeliveryRecovery
		Record   recordSSZ
	}{recovery, wire})
}

// MarshalResultConflict preserves the observed object and complete signed
// result in their original evidence format, without exporting a mutable copy.
func MarshalResultConflict[T PublicAuction | DeliveryAuthorization](observed *T, result SignedRecord) ([]byte, error) {
	wire, err := result.record.wire()
	if err != nil {
		return nil, err
	}
	return MarshalSSZ(&struct {
		Observed T
		Result   recordSSZ
	}{*observed, wire})
}

// TakeSignedRecord consumes a freshly decoded record on success. All its
// fields must be exclusive, including the producer, keys and witnesses.
func TakeSignedRecord(r *Record) (SignedRecord, error) {
	s, err := (SignedRecord{record: *r}).Open()
	if err == nil {
		*r = Record{}
	}
	return s, err
}

// BindResult attaches the completed decision and private witnesses to the
// delivery used by evaluation. It does not authorize the signing request.
func (c Candidate) BindResult(r *Record) (SignedRecord, error) {
	f, err := c.Replay(r)
	if err != nil {
		return SignedRecord{}, err
	}
	return f.bindFields(r)
}

func (s SignedRecord) WithSignature(sig NativeSignature) SignedRecord {
	s.record.Signature = bytes.Clone(sig)
	return s
}

func (s SignedRecord) Header() ResultHeader { return s.record.Header }
func (s SignedRecord) SignedHeader() SignedHeader {
	return SignedHeader{Header: s.record.Header, Signature: bytes.Clone(s.record.Signature)}
}

func (s SignedRecord) Open() (SignedRecord, error) {
	if s.native.Public().Kind() != 0 {
		return s, nil
	}
	b, err := s.record.Body()
	if err != nil {
		return SignedRecord{}, err
	}
	s.native, err = projectNative(s.record.Header, b, s.record.OriginalInput, nil)
	if err != nil {
		return SignedRecord{}, err
	}
	return s, nil
}

// Native returns an unusable zero replay until Open succeeds.
func (s SignedRecord) Native() NativeReplay { return s.native }

// VerifyKeyRevealWitnesses checks the retained witnesses without exporting
// the private fields of an opened record.
func (s SignedRecord) VerifyKeyRevealWitnesses(policy SignaturePolicy) error {
	return s.native.Public().VerifyKeyRevealWitnesses(policy, NetworkInstanceID(s.BuildContext().NetworkInstanceID), s.record.KeyRevealWitnesses)
}

// BindRecord checks an independently supplied record including the entire
// private opening. The caller still has to verify its signatures and proofs.
func (f NativeReplay) BindRecord(r *Record) (SignedRecord, error) {
	if !f.Matches(r) {
		return SignedRecord{}, errors.New("signed history differs from replay record")
	}
	return f.bindFields(r)
}

func (f NativeReplay) bindFields(r *Record) (SignedRecord, error) {
	copy := *r
	copy.detachWitnesses()
	return f.TakeWitnesses(copy.RawSignatures(), copy.SignerKeys, copy.KeyRevealWitnesses)
}

// TakeWitnesses takes exclusive ownership of all signature, key and sidecar
// buffers on success. The replay already owns its original field.
func (f NativeReplay) TakeWitnesses(sigs []NativeSignature, keys []SigningKey, reveals []KeyRevealSidecar) (SignedRecord, error) {
	if err := f.CheckWitnesses(sigs, keys, reveals); err != nil {
		return SignedRecord{}, err
	}
	r := f.public.body.signed(f.public.header, f.original(), sigs, keys, reveals)
	return SignedRecord{r, f}, nil
}

func (r *Record) detachWitnesses() {
	r.Signature = bytes.Clone(r.Signature)
	r.Winner.Signature = bytes.Clone(r.Winner.Signature)
	r.SignerKeys = cloneSignerKeys(r.SignerKeys)
	r.KeyRevealWitnesses = CloneKeyRevealWitnesses(r.KeyRevealWitnesses)
}

func cloneSignerKeys(keys []SigningKey) []SigningKey {
	out := slices.Clone(keys)
	for i, k := range keys {
		out[i] = k.Clone()
	}
	return out
}

// SameWitnesses compares all variable fields omitted from unsigned history.
func (s SignedRecord) SameWitnesses(other SignedRecord) bool {
	a, b := &s.record, &other.record
	return bytes.Equal(a.Signature, b.Signature) && bytes.Equal(a.Winner.Signature, b.Winner.Signature) &&
		slices.EqualFunc(a.SignerKeys, b.SignerKeys, SigningKey.Equal) &&
		slices.EqualFunc(a.KeyRevealWitnesses, b.KeyRevealWitnesses, KeyRevealSidecar.Equal)
}

// MatchesSelection includes the exact winning signature from the local journal.
func (s SignedRecord) MatchesSelection(selected *Record) bool {
	r := &s.record
	return selected.Open == r.Open && selected.Selection == r.Selection && selected.Winner.Bid == r.Winner.Bid &&
		selected.Winner.Descriptor == r.Winner.Descriptor && bytes.Equal(selected.Winner.Signature, r.Winner.Signature)
}

func (s SignedRecord) WitnessCount() int { return len(s.record.KeyRevealWitnesses) }

// MatchesWitnessPrefix compares every retained opening, including unused proof bytes.
func (s SignedRecord) MatchesWitnessPrefix(delivered []KeyRevealSidecar) bool {
	n := s.WitnessCount()
	return n <= len(delivered) && slices.EqualFunc(s.record.KeyRevealWitnesses, delivered[:n], KeyRevealSidecar.Equal)
}

// KeyRevealWitnesses returns only the mutable openings needed by execution.
func (s SignedRecord) KeyRevealWitnesses() []KeyRevealSidecar {
	return CloneKeyRevealWitnesses(s.record.KeyRevealWitnesses)
}

func (s SignedRecord) SignerKeys() []SigningKey { return cloneSignerKeys(s.record.SignerKeys) }

func CloneKeyRevealWitnesses(in []KeyRevealSidecar) []KeyRevealSidecar {
	out := slices.Clone(in)
	for i, w := range in {
		out[i].Proof = bytes.Clone(w.Proof)
		out[i].PublicKey = bytes.Clone(w.PublicKey)
	}
	return out
}

// Fields exports independent role and decision fields without copying the
// candidate. Use MarshalSSZ or Record when the complete payload is needed.
func (s SignedRecord) Fields() Record {
	r := s.record
	r.OriginalInput = nil
	if r.Validator != nil {
		v := *r.Validator
		r.Validator = &v
	}
	r.detachWitnesses()
	return r
}

func (s SignedRecord) Record() *Record {
	r := s.Fields()
	r.OriginalInput = bytes.Clone(s.record.OriginalInput)
	return &r
}
func (s SignedRecord) MarshalSSZ() ([]byte, error) { return s.record.MarshalSSZ() }

func (s SignedRecord) MatchesWire(raw []byte) (bool, error) {
	r := &s.record
	wire, err := s.native.signedWire(r.RawSignatures(), r.SignerKeys, r.KeyRevealWitnesses)
	if err != nil {
		return false, err
	}
	return matchesSSZ(&wire, raw)
}

func (s SignedRecord) BuildContext() BuildContext { return s.record.BuildContext() }
func (s SignedRecord) Attempt() uint64            { return s.record.Open.Attempt }

// CandidateBytes borrows the immutable field of an unopened signed record.
// It supplies no evidence of attribution, validity or authorization.
func (s SignedRecord) CandidateBytes() CandidateBytes {
	return CandidateBytes{raw: s.record.OriginalInput}
}

// WithReplay attaches the evaluated projection without trusting a common
// header as evidence that the original or the body matched.
func (s SignedRecord) WithReplay(f NativeReplay) (SignedRecord, error) {
	if !f.Matches(&s.record) {
		return SignedRecord{}, errors.New("signed record differs from replay")
	}
	s.record.OriginalInput = f.original()
	s.native = f
	return s, nil
}

func (h SignedHeader) Clone() SignedHeader {
	h.Signature = bytes.Clone(h.Signature)
	return h
}
