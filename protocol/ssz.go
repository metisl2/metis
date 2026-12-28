package protocol

import (
	"bytes"

	"github.com/ethereum/go-ethereum/common"
	dynssz "github.com/pk910/dynamic-ssz"
)

var sszCodec = dynssz.NewDynSsz(nil)

func UnmarshalSSZ[T any](value *T, input []byte) error {
	return sszCodec.UnmarshalSSZ(value, input)
}
func SizeSSZ[T any](value *T) (int, error)              { return sszCodec.SizeSSZ(value) }
func MarshalSSZ[T any](value *T) ([]byte, error)        { return sszCodec.MarshalSSZ(value) }
func HashTreeRoot[T any](value *T) (common.Hash, error) { return sszCodec.HashTreeRoot(value) }

// Compare the canonical encoding directly with the delivery. Keep codec
// failures distinct from a mismatch when judging malformed candidates.
func matchesSSZ[T any](value *T, raw []byte) (bool, error) {
	w := sszComparison{remaining: raw}
	err := sszCodec.MarshalSSZWriter(value, &w)
	return err == nil && !w.different && len(w.remaining) == 0, err
}

type sszComparison struct {
	remaining []byte
	different bool
}

func (w *sszComparison) Write(p []byte) (int, error) {
	if !bytes.HasPrefix(w.remaining, p) {
		w.different = true
	} else {
		w.remaining = w.remaining[len(p):]
	}
	return len(p), nil
}
