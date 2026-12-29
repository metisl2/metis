package protocol

import (
	"bytes"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
)

var ErrKeyRevealFaultLocator = errors.New("predicate 3 requires exactly one valid key reveal fault locator")

// NativeReplay owns the delivered bytes. Only a penalty needs separate storage.
type NativeReplay struct {
	public          PublicReplay
	invalidOriginal []byte
	invalidLayout   candidateLayout
}

func (f NativeReplay) Public() PublicReplay { return f.public }

func (f NativeReplay) original() []byte {
	if f.public.Kind() == InvalidPayload {
		return f.invalidOriginal
	}
	return f.public.tail
}

func (f NativeReplay) AppendOriginal(dst []byte) []byte { return append(dst, f.original()...) }

func (f NativeReplay) EqualOriginal(raw []byte) bool {
	return f.public.Kind() != 0 && bytes.Equal(f.original(), raw)
}

func (f NativeReplay) Equal(other NativeReplay) bool {
	return f.public.Equal(other.public) && bytes.Equal(f.invalidOriginal, other.invalidOriginal)
}

// Matches compares the signed carrier's complete inputs without retaining
// its mutable buffers. Signature authorization is a separate check.
func (f NativeReplay) Matches(record *Record) bool {
	if record == nil || record.Header != f.public.header || !f.EqualOriginal(record.OriginalInput) {
		return false
	}
	body, err := record.Body()
	return err == nil && f.public.body.equal(body)
}

func (r *Record) NativeReplay() (NativeReplay, error) {
	b, err := r.Body()
	if err != nil {
		return NativeReplay{}, err
	}
	f, err := projectNative(r.Header, b, r.OriginalInput, nil)
	if err != nil {
		return NativeReplay{}, err
	}
	if f.public.Kind() == InvalidPayload {
		f.invalidOriginal = bytes.Clone(r.OriginalInput)
	} else if f.public.Kind() == Normal {
		f.public.tail = bytes.Clone(r.OriginalInput)
	}
	return f, nil
}

func DecodeNativeReplay(raw []byte) (NativeReplay, error) {
	h, b, original, err := decodeReplayWire(raw)
	if err != nil {
		return NativeReplay{}, err
	}
	canonical := raw
	if CommitResult(h.Kind) == InvalidPayload {
		canonical = nil
	}
	return projectNative(h, b, original, canonical)
}

// OpenNative keeps an isolated copy of any retained external bytes.
func (p PublicReplay) OpenNative(original []byte) (NativeReplay, error) {
	if p.Kind() != InvalidPayload {
		return p.OpenNativeOwned(original)
	}
	if len(original) > MaxCandidateBytes {
		return NativeReplay{}, errProduction
	}
	return p.OpenNativeOwned(bytes.Clone(original))
}

// OpenNativeOwned takes exclusive ownership on success. The caller must
// never reuse or return the buffer to a pool.
func (p PublicReplay) OpenNativeOwned(original []byte) (NativeReplay, error) {
	switch p.Kind() {
	case Normal, NoReveal:
		if len(original) != 0 {
			return NativeReplay{}, errors.New("unexpected extra candidate")
		}
		return NativeReplay{public: p}, nil
	case InvalidPayload:
		if len(original) == 0 {
			return NativeReplay{}, ErrMissingCandidate
		}
		a, _ := p.body.Auction()
		if !a.Winner.Descriptor.MatchesCandidate(original) {
			return NativeReplay{}, errors.New("unattributable candidate")
		}
		c, err := TakeCandidate(original)
		if err != nil {
			return NativeReplay{}, err
		}
		tail, err := c.penaltyTail(a.Decision)
		if err != nil {
			return NativeReplay{}, err
		}
		if !bytes.Equal(tail, p.tail) {
			return NativeReplay{}, errors.New("invalid candidate differs from public replay")
		}
		return NativeReplay{public: p, invalidOriginal: original, invalidLayout: c.layout}, nil
	default:
		return NativeReplay{}, errProduction
	}
}

// projectNative borrows original. Callers either transfer the decoded field
// or detach any retained bytes before returning to an external caller.
func projectNative(h ResultHeader, b ResultBody, original, canonical []byte) (NativeReplay, error) {
	if len(original) > MaxCandidateBytes {
		return NativeReplay{}, errProduction
	}
	if _, err := b.checkPayload(CommitResult(h.Kind), CandidateBytes{raw: original}, false); err != nil {
		return NativeReplay{}, err
	}
	var c Candidate
	if len(original) > 0 {
		var err error
		c, err = TakeCandidate(original)
		if err != nil {
			return NativeReplay{}, err
		}
	}
	return c.project(h, b, canonical)
}

// Replay binds a previously inspected delivery to a completed decision.
// A supplied external original is independently compared before projection.
func (c Candidate) Replay(r *Record) (NativeReplay, error) {
	if len(r.OriginalInput) != 0 && !c.EqualOriginal(r.OriginalInput) {
		return NativeReplay{}, errProduction
	}
	b, err := r.Body()
	if err != nil {
		return NativeReplay{}, err
	}
	if _, err = b.checkPayload(CommitResult(r.Header.Kind), c.data, false); err != nil {
		return NativeReplay{}, err
	}
	return c.project(r.Header, b, nil)
}

func (c Candidate) project(h ResultHeader, b ResultBody, canonical []byte) (NativeReplay, error) {
	f := NativeReplay{public: PublicReplay{header: h, body: b}}
	switch f.public.Kind() {
	case Normal:
		if _, err := c.View(); err != nil {
			return NativeReplay{}, err
		}
		f.public.tail, f.public.candidateLayout = c.data.raw, c.layout
	case InvalidPayload:
		tail, err := c.penaltyTail(b.Decision())
		if err != nil {
			return NativeReplay{}, err
		}
		f.invalidOriginal, f.invalidLayout = c.data.raw, c.layout
		f.public.tail = bytes.Clone(tail)
		if len(tail) != 0 {
			// Keep only the inspected prefix, independent of the private suffix.
			f.public.reveals = slices.Clone(c.layout.reveals[:len(tail)/KeyRevealCommitmentBytes])
		}
	}
	if err := f.public.complete(canonical); err != nil {
		return NativeReplay{}, err
	}
	return f, nil
}

// Derive the inspected prefix independently of a supplied public record.
// The returned tail aliases original only during comparison or projection.
func (c Candidate) penaltyTail(decision AuctionDecision) ([]byte, error) {
	if decision.Predicate == InvalidCandidateSSZPredicate {
		if c.Malformed() {
			return nil, nil
		}
		return nil, errors.New("canonical candidate contradicts malformed decision")
	}
	if _, err := c.View(); err != nil {
		return nil, err
	}
	if decision.Predicate == InvalidTransactionCountPredicate {
		return nil, nil
	}
	fault, err := decision.KeyRevealFault()
	if err != nil {
		return nil, err
	}
	n := len(c.layout.reveals)
	if fault != nil {
		if int(fault.Index) >= n {
			return nil, ErrKeyRevealFaultLocator
		}
		n = fault.WitnessCount()
	}
	return c.data.raw[c.layout.end : c.layout.end+n*KeyRevealCommitmentBytes], nil
}

type ReplayBid struct {
	Bid        Bid
	Descriptor ObjectDescriptor
}

// Body checks the production branch without requiring a decided result.
// Live rounds and signed evidence must remain usable before replay validation.
func (r *Record) Body() (ResultBody, error) {
	winner := ReplayBid{r.Winner.Bid, r.Winner.Descriptor}
	if r.Validator != nil {
		if len(r.Winner.Signature) != 0 || r.Open != (Open{}) || winner != (ReplayBid{}) || r.Selection != (Selection{}) || !r.Decision.Equal(AuctionDecision{}) {
			return ResultBody{}, errProduction
		}
		return r.Validator.Body(), nil
	}
	return (AuctionBuild{r.Open, winner, r.Selection, r.Decision}).Body()
}

// HistoryEvidenceRange covers one signature proof or a whole finalized settlement.
// ID is the proof artifact ID or the Accepted record's ordered BatchCommitment.
type HistoryEvidenceRange struct {
	Start, End uint64
	ID         common.Hash
}
