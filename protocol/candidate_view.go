package protocol

import (
	"bytes"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/core/types"
)

// CandidateBytes holds an immutable, unscanned delivery. A descriptor is
// retained only when it was derived from these exact bytes. No caller can
// substitute a different descriptor or the layout of another delivery.
type CandidateBytes struct {
	raw        []byte
	descriptor ObjectDescriptor
}

func (b CandidateBytes) describe() ObjectDescriptor {
	if b.descriptor.ObjectType != 0 {
		return b.descriptor
	}
	return DescribeObject(CandidateObject, NativeSSZ, b.raw)
}

func (b CandidateBytes) Present() bool { return len(b.raw) != 0 }

// OpenFor authenticates these bytes against the selected production.
func (b CandidateBytes) OpenFor(r *Record) (Candidate, error) {
	b, err := b.attribute(r)
	if err != nil {
		return Candidate{}, err
	}
	return b.Open()
}

// SnapshotCandidate checks attribution before copying mutable caller bytes.
func (r *Record) SnapshotCandidate() (Candidate, error) {
	b, err := (CandidateBytes{raw: r.OriginalInput}).attribute(r)
	if err != nil {
		return Candidate{}, err
	}
	b.raw = bytes.Clone(b.raw)
	return b.Open()
}

func (b CandidateBytes) attribute(r *Record) (CandidateBytes, error) {
	if len(b.raw) > MaxCandidateBytes {
		return CandidateBytes{}, errProduction
	}
	if r.Validator != nil {
		body, err := r.Body()
		if err != nil {
			return CandidateBytes{}, err
		}
		b.descriptor = b.describe()
		if _, err = body.checkPayload(CommitResult(r.Header.Kind), b, false); err != nil {
			return CandidateBytes{}, err
		}
	} else {
		if uint64(len(b.raw)) != r.Winner.Descriptor.OriginalByteLength || r.Winner.Descriptor != b.describe() {
			return CandidateBytes{}, errors.New("unattributable reveal bytes")
		}
		b.descriptor = r.Winner.Descriptor
	}
	return b, nil
}

// Candidate owns a delivery before any decision is made. A nonempty
// malformed delivery is still evidence, but cannot produce a view.
type Candidate struct {
	data   CandidateBytes
	layout candidateLayout
}

// NewCandidate isolates a caller's mutable input.
func NewCandidate(raw []byte) (Candidate, error) {
	if len(raw) > MaxCandidateBytes {
		return Candidate{}, errProduction
	}
	return TakeCandidate(bytes.Clone(raw))
}

// TakeCandidate takes exclusive ownership on success. Do not reuse or
// recycle the input afterwards, even if it was not a canonical candidate.
func TakeCandidate(raw []byte) (Candidate, error) {
	return CandidateBytes{raw: raw}.Open()
}

// Open validates the layout after attribution and receipt timing.
func (b CandidateBytes) Open() (Candidate, error) {
	raw := b.raw
	if len(raw) == 0 {
		return Candidate{}, ErrMissingCandidate
	}
	layout, err := scanCandidate(raw)
	if err != nil && !errors.Is(err, errCandidateEncoding) {
		return Candidate{}, err
	}
	return Candidate{b, layout}, nil
}

func (c Candidate) Present() bool   { return len(c.data.raw) != 0 }
func (c Candidate) Malformed() bool { return c.Present() && c.layout.end == 0 }
func (c Candidate) Descriptor() ObjectDescriptor {
	return c.data.describe()
}
func (c Candidate) CheckPayload(r *Record) error {
	b, err := r.Body()
	if err != nil {
		return err
	}
	_, err = b.checkPayload(CommitResult(r.Header.Kind), c.data, false)
	return err
}

func (c Candidate) EqualOriginal(raw []byte) bool { return bytes.Equal(c.data.raw, raw) }

func (f NativeReplay) Candidate() Candidate {
	c := Candidate{data: CandidateBytes{raw: f.original()}, layout: f.invalidLayout}
	if f.public.Kind() == Normal {
		c.layout = f.public.candidateLayout
	}
	if a, ok := f.public.body.Auction(); ok && c.Present() {
		c.data.descriptor = a.Winner.Descriptor
	}
	return c
}

// CandidateView has no mutable exports and never retains decoded transactions.
type CandidateView struct {
	raw    []byte
	layout candidateLayout
}

func (c Candidate) View() (CandidateView, error) {
	if len(c.data.raw) == 0 {
		return CandidateView{}, ErrMissingCandidate
	}
	if c.layout.end == 0 {
		return CandidateView{}, errCandidateEncoding
	}
	return CandidateView{c.data.raw, c.layout}, nil
}

func (v CandidateView) check() error {
	if v.layout.end == 0 {
		return ErrMissingCandidate
	}
	return nil
}
func (v CandidateView) EncodedSize() (int, error)      { return len(v.raw), v.check() }
func (v CandidateView) TransactionCount() (int, error) { return v.layout.count, v.check() }
func (v CandidateView) KeyRevealCount() (int, error)   { return len(v.layout.reveals), v.check() }
func (v CandidateView) KeyReveals() ([]KeyRevealCommitment, error) {
	return slices.Clone(v.layout.reveals), v.check()
}

// TransactionEncodingError identifies only failures from the envelope
// decoder. Missing data and invalid reader indices are caller errors.
type TransactionEncodingError struct{ Err error }

func (e *TransactionEncodingError) Error() string { return e.Err.Error() }
func (e *TransactionEncodingError) Unwrap() error { return e.Err }

func (v CandidateView) DecodeTransaction(i int) (*types.Transaction, error) {
	n, err := v.TransactionCount()
	if err != nil {
		return nil, err
	}
	if i < 0 || i >= n {
		return nil, errors.New("candidate transaction index out of range")
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(v.layout.transaction(v.raw, i)); err != nil {
		return nil, &TransactionEncodingError{err}
	}
	return tx, nil
}
