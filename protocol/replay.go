package protocol

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

var ErrKeyRevealFaultLocator = errors.New("predicate 3 requires exactly one valid key reveal fault locator")

// NativeReplay owns the delivered bytes. Only a penalty needs separate storage.
type NativeReplay struct {
	public          PublicReplay
	invalidOriginal []byte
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

func (f NativeReplay) DecodeCandidate() (CandidateInput, error) {
	if f.public.Kind() == 0 || f.public.Kind() == NoReveal {
		return CandidateInput{}, ErrMissingCandidate
	}
	var input CandidateInput
	err := UnmarshalSSZ(&input, f.original())
	return input, err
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
	p, err := r.PublicReplay()
	if err != nil {
		return NativeReplay{}, err
	}
	f := NativeReplay{public: p}
	if p.Kind() == InvalidPayload {
		f.invalidOriginal = bytes.Clone(r.OriginalInput)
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
	p, err := projectNative(h, b, original, canonical)
	if err != nil {
		return NativeReplay{}, err
	}
	f := NativeReplay{public: p}
	if p.Kind() == InvalidPayload {
		f.invalidOriginal = original
	}
	return f, nil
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
		if uint64(len(original)) != a.Winner.Descriptor.OriginalByteLength || DescribeObject(CandidateObject, NativeSSZ, original) != a.Winner.Descriptor {
			return NativeReplay{}, errors.New("unattributable candidate")
		}
		tail, err := penaltyTail(a.Decision, original)
		if err != nil {
			return NativeReplay{}, err
		}
		if !bytes.Equal(tail, p.tail) {
			return NativeReplay{}, errors.New("invalid candidate differs from public replay")
		}
		return NativeReplay{public: p, invalidOriginal: original}, nil
	default:
		return NativeReplay{}, errProduction
	}
}

func projectNative(h ResultHeader, b ResultBody, original, canonical []byte) (PublicReplay, error) {
	if _, err := b.checkPayload(CommitResult(h.Kind), original, false); err != nil {
		return PublicReplay{}, err
	}
	tail := original
	if CommitResult(h.Kind) == NoReveal {
		tail = nil
	}
	if CommitResult(h.Kind) == InvalidPayload {
		var err error
		tail, err = penaltyTail(b.Decision(), original)
		if err != nil {
			return PublicReplay{}, err
		}
	}
	p := PublicReplay{header: h, body: b, tail: tail}
	if err := p.complete(canonical); err != nil {
		return PublicReplay{}, err
	}
	return p, nil
}

// Derive the inspected prefix independently of a supplied public record.
func penaltyTail(decision AuctionDecision, original []byte) ([]byte, error) {
	input, err := canonicalCandidate(original)
	if decision.Predicate == InvalidCandidateSSZPredicate {
		if errors.Is(err, errCandidateEncoding) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return nil, errors.New("canonical candidate contradicts malformed decision")
	}
	if err != nil {
		return nil, err
	}
	if decision.Predicate == InvalidTransactionCountPredicate {
		return nil, nil
	}
	fault, err := decision.KeyRevealFault()
	if err != nil {
		return nil, err
	}
	reveals := input.KeyReveals
	if fault != nil {
		if int(fault.Index) >= len(reveals) {
			return nil, ErrKeyRevealFaultLocator
		}
		reveals = reveals[:fault.WitnessCount()]
	}
	if len(reveals) == 0 {
		return nil, nil
	}
	return MarshalSSZ(&reveals)
}

var errCandidateEncoding = errors.New("noncanonical candidate encoding")

func canonicalCandidate(raw []byte) (CandidateInput, error) {
	var input CandidateInput
	if err := UnmarshalSSZ(&input, raw); err != nil {
		return input, errors.Join(errCandidateEncoding, err)
	}
	encoded, err := MarshalSSZ(&input)
	if err != nil {
		return input, err
	}
	if !bytes.Equal(encoded, raw) {
		return input, errCandidateEncoding
	}
	return input, nil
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
