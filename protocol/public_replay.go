package protocol

import (
	"bytes"
	"errors"
)

var ErrMissingCandidate = errors.New("native invalid candidate required")

// PublicOnly distinguishes the public projection of an invalid result, even
// when no reveal was inspected. An empty list is a real, present SSZ field.
func (r ReplayRecord) PublicOnly() bool { return r.invalidTail != nil }

func (r ReplayRecord) ReplayTail() []byte {
	if r.PublicOnly() {
		return r.invalidTail
	}
	return r.OriginalInput
}

// CheckInvalidExtent checks necessary length conditions only. State opens the
// entire candidate and checks the historical transaction limit and first fault.
func (d AuctionDecision) CheckInvalidExtent(length, limit, maxTransactions uint64, tail int) error {
	if length == 0 || length > limit || limit > MaxCandidateBytes || tail < 0 || tail%KeyRevealCommitmentBytes != 0 || tail > MaxKeyRevealsPerCandidate*KeyRevealCommitmentBytes {
		return errProduction
	}
	fault, err := d.KeyRevealFault()
	if err != nil {
		return err
	}
	minimum := uint64(8 + tail)
	switch d.Predicate {
	case InvalidCandidateSSZPredicate:
		if tail != 0 {
			return errProduction
		}
		minimum = 1
	case InvalidTransactionCountPredicate:
		if tail != 0 || maxTransactions >= MaxCandidateTransactions {
			return errProduction
		}
		minimum = 8 + 4*(maxTransactions+1)
	case InvalidKeyRevealPredicate:
		if tail != fault.WitnessCount()*KeyRevealCommitmentBytes {
			return ErrKeyRevealFaultLocator
		}
		minimum = 8 + (uint64(fault.Index)+1)*KeyRevealCommitmentBytes
	case InvalidTransactionPredicate:
		minimum += 4
	case InvalidExecutionHashPredicate, InvalidExecutionBlockSizePredicate:
	default:
		return errProduction
	}
	if length < minimum {
		return errProduction
	}
	return nil
}

// PublicReplay projects a native record after verifying the exact opening.
func (r ReplayRecord) PublicReplay() (ReplayRecord, error) {
	if CommitResult(r.Header.Kind) != InvalidPayload || r.PublicOnly() {
		return r, nil
	}
	entries, err := r.KeyRevealAuthStatements()
	if err != nil {
		return ReplayRecord{}, err
	}
	tail := make([]byte, 0, len(entries)*KeyRevealCommitmentBytes)
	for _, entry := range entries {
		c := entry.Commitment()
		raw, err := MarshalSSZ(&c)
		if err != nil {
			return ReplayRecord{}, err
		}
		tail = append(tail, raw...)
	}
	r.OriginalInput = nil
	r.invalidTail = tail
	return r, r.CheckInvalidProjection(MinTransactions)
}

func (r *Record) PublicReplay() (ReplayRecord, error) {
	f, err := r.ReplayInputs()
	if err != nil {
		return ReplayRecord{}, err
	}
	return f.PublicReplay()
}

func (r ReplayRecord) PublicSSZ() ([]byte, error) {
	p, err := r.PublicReplay()
	if err != nil {
		return nil, err
	}
	return p.MarshalSSZ()
}

func (r ReplayRecord) EqualPublic(other *ReplayRecord) bool {
	if other == nil {
		return false
	}
	p, err := r.PublicReplay()
	if err != nil {
		return false
	}
	q, err := other.PublicReplay()
	return err == nil && p.EqualInputs(&q)
}

func (r ReplayRecord) CheckInvalidProjection(maxTransactions uint64) error {
	a, ok := r.Auction()
	if !ok || !r.PublicOnly() || len(r.OriginalInput) != 0 || CommitResult(r.Header.Kind) != InvalidPayload {
		return errProduction
	}
	if _, err := r.checkPayload(true); err != nil {
		return err
	}
	return a.Decision.CheckInvalidExtent(a.Winner.Descriptor.OriginalByteLength, a.Open.MaxCandidateBytes, maxTransactions, len(r.invalidTail))
}

// WithCandidate only accepts a preimage that reproduces this exact public list.
func (r ReplayRecord) WithCandidate(original []byte) (ReplayRecord, error) {
	if !r.PublicOnly() || len(original) == 0 {
		return ReplayRecord{}, ErrMissingCandidate
	}
	full := r
	full.invalidTail = nil
	full.OriginalInput = original
	p, err := full.PublicReplay()
	if err != nil {
		return ReplayRecord{}, err
	}
	if !p.EqualInputs(&r) {
		return ReplayRecord{}, errors.New("invalid candidate differs from public replay")
	}
	return full, nil
}

func (r *ReplayRecord) setPublicTail(tail []byte) error {
	r.OriginalInput = nil
	r.invalidTail = append([]byte{}, tail...)
	return r.CheckInvalidProjection(MinTransactions)
}

// UnmarshalPublicSSZ selects the public schema before interpreting the tail.
// UnmarshalSSZ, signed records and native replay transport always select F.
func (r *ReplayRecord) UnmarshalPublicSSZ(raw []byte) error {
	var p ReplayRecord
	if err := p.UnmarshalSSZ(raw); err != nil {
		return err
	}
	if CommitResult(p.Header.Kind) == InvalidPayload {
		if err := p.setPublicTail(p.OriginalInput); err != nil {
			return err
		}
	}
	canonical, err := p.MarshalSSZ()
	if err != nil || !bytes.Equal(canonical, raw) {
		return errors.New("noncanonical public replay")
	}
	*r = p
	return nil
}

// ExpandedSize is a resource reservation. Hashes use the actual public size.
func (r ReplayRecord) ExpandedSize() int {
	n := r.SizeSSZ()
	if r.PublicOnly() {
		a, _ := r.Auction()
		n += max(0, int(a.Winner.Descriptor.OriginalByteLength)-len(r.invalidTail)) // #nosec G115 -- public tails require CheckInvalidExtent.
	}
	return n
}
