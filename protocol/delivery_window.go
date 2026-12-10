package protocol

import (
	"errors"
	"math/bits"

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
