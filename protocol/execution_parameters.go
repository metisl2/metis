package protocol

import (
	"errors"

	"github.com/ethereum/go-ethereum/params"
)

const (
	MinGasLimit       = 30_000_000
	MinTransactions   = 1024
	MinCandidateBytes = 1 << 20
	MaxEncodedTxBytes = 1 << 20
)

// ExecutionParameters is the successor policy authenticated by the native root.
type ExecutionParameters struct {
	TargetGasLimit, MaxTransactions, MaxCandidateBytes uint64
}

func (p ExecutionParameters) Validate(parent uint64) error {
	if parent < MinGasLimit || parent > p.TargetGasLimit || p.TargetGasLimit > params.MaxGasLimit ||
		p.MaxTransactions < MinTransactions || p.MaxTransactions > MaxCandidateTransactions ||
		p.MaxCandidateBytes < MinCandidateBytes || p.MaxCandidateBytes > MaxCandidateBytes {
		return errors.New("invalid execution parameters or parent gas limit")
	}
	return nil
}

func (p ExecutionParameters) NextGasLimit(parent uint64) (uint64, error) {
	if err := p.Validate(parent); err != nil {
		return 0, err
	}
	return parent + min(parent/params.GasLimitBoundDivisor-1, p.TargetGasLimit-parent), nil
}

func (p ExecutionParameters) AdmissionLimit(parent uint64) (uint64, error) {
	next, err := p.NextGasLimit(parent)
	return min(parent, next, params.MaxTxTotalGas), err
}
