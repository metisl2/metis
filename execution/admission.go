package execution

import (
	"errors"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// AdmissionFailure requires a first transaction fault and all reads through it.
// Stateless verification consumes an existing witness and collects no new one.
type AdmissionFailure struct {
	*TransactionError
	Witness *stateless.Witness
}

func (e *AdmissionFailure) Unwrap() error { return e.TransactionError }

// TransactionToMessage checks the sender before converting the fee and value
// fields. Only pure envelope errors can originate from the V1 sender check.
func messageFault(tx *types.Transaction, signer types.Signer, err error) string {
	switch {
	case errors.Is(err, types.ErrInvalidChainId):
		return "chain ID"
	case errors.Is(err, core.ErrFeeCapVeryHigh):
		return "fee width"
	case errors.Is(err, core.ErrTipVeryHigh):
		return "tip width"
	}
	if _, senderErr := types.Sender(signer, tx); senderErr != nil {
		return "transaction signature"
	}
	if tx.Value().BitLen() > 256 {
		return "value width"
	}
	return ""
}

// Only inspect the error returned by ApplyMessage. REVERT, OOG and other
// receipt failures are execution outcomes. Unknown errors stop the round.
func admissionReason(err error) string {
	switch {
	case errors.Is(err, core.ErrNonceTooHigh), errors.Is(err, core.ErrNonceTooLow), errors.Is(err, core.ErrNonceMax):
		return "nonce"
	case errors.Is(err, core.ErrGasLimitTooHigh):
		return "transaction total gas limit exceeded"
	case errors.Is(err, core.ErrSenderNoEOA):
		return "sender code"
	case errors.Is(err, core.ErrTipAboveFeeCap):
		return "tip above cap"
	case errors.Is(err, core.ErrFeeCapTooLow):
		return "fee below base"
	case errors.Is(err, core.ErrEmptyAuthList):
		return "empty authorization list"
	case errors.Is(err, vm.ErrMaxInitCodeSizeExceeded):
		return "initcode length"
	case errors.Is(err, core.ErrGasLimitReached):
		return "block gas limit reached"
	case errors.Is(err, core.ErrInsufficientFunds):
		return "gas purchase"
	case errors.Is(err, core.ErrIntrinsicGas):
		return "intrinsic gas"
	case errors.Is(err, core.ErrFloorDataGas):
		return "floor gas"
	}
	return ""
}
