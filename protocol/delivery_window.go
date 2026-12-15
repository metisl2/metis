package protocol

import (
	"errors"
	"math/bits"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// CircuitWindow records local measurements from one authenticated delivery stream.
// ClosedNanos is set only after the peer returns an empty closing frame.
type CircuitWindow struct {
	Gateway, Winner                    []byte `ssz-max:"128"`
	SentNanos, ReadyNanos, ClosedNanos uint64
	MaxGapNanos, ElapsedNanos, Probes  uint64
	ClockRollback                      bool
}

// CircuitJudgment binds local delivery measurements to the signed auction and recovery round.
type CircuitJudgment struct {
	Auction, Selection common.Hash
	Recovery           DeliveryRecovery
	Window             CircuitWindow
}

// NoticeLeadSeconds is the lead required by the supported historical Protocol Profiles.
const NoticeLeadSeconds uint64 = 1

// DecisionDeadline validates and resolves the window committed by a final Result.
func DecisionDeadline(o Open, selected Selection, start uint64) (uint64, error) {
	if end, carry := bits.Add64(selected.SignedTime, o.RevealWindow, 0); carry != 0 || end != selected.RevealDeadline {
		return 0, errors.New("invalid selection window")
	}
	if !CompatibleDecisionWindow(o, selected.SignedTime, start) {
		return 0, errors.New("invalid recovery window")
	}
	end, carry := bits.Add64(start, o.RevealWindow, 0)
	if carry != 0 {
		return 0, errors.New("decision deadline overflow")
	}
	return end, nil
}

// CompatibleDecisionWindow permits the known window or a legally later window.
func CompatibleDecisionWindow(o Open, known, decision uint64) bool {
	if known == decision {
		return true
	}
	end, carry := bits.Add64(known, o.RevealWindow, 0)
	if carry != 0 {
		return false
	}
	minimum, carry := bits.Add64(end, NoticeLeadSeconds, 0)
	return carry == 0 && decision > minimum
}

const minimumNoticeLead = 500 * time.Millisecond
const maximumProbeGap = 500 * time.Millisecond

// CoversDeliveryWindow applies the local absence policy to a single stream's
// measurements. Service duration uses the monotonic clock, deadlines use Unix time.
func (w *CircuitWindow) CoversDeliveryWindow(authorized, start, end, at uint64) bool {
	const second = uint64(time.Second)
	if len(w.Gateway) == 0 || len(w.Winner) == 0 || w.Probes == 0 || w.ClockRollback || w.MaxGapNanos > uint64(maximumProbeGap) {
		return false
	}
	if w.SentNanos > w.ReadyNanos || w.ReadyNanos/second != authorized || w.ClosedNanos/second <= end || w.ClosedNanos/second > at {
		return false
	}
	if start > authorized && start*second-w.ReadyNanos < uint64(minimumNoticeLead) {
		return false
	}
	return w.ElapsedNanos/second >= end-start
}
