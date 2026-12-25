package bridge

import (
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
)

const AcceptedRecordBytes = 12 * 32

var evidenceArgs = abi.Arguments{{Type: abiType("bytes32[12]")}, rawBytes}

// RootEvidence contains an exact Accepted record and the canonical proof bytes.
// The on-chain digest covers only the latter.
func RootEvidence(record, proof []byte) ([]byte, error) {
	if len(record) != AcceptedRecordBytes {
		return nil, errors.New("wrong Accepted record size")
	}
	var fields [12][32]byte
	for i := range fields {
		fields[i] = [32]byte(record[32*i:])
	}
	return evidenceArgs.Pack(fields, proof)
}

func DecodeRootEvidence(raw []byte) ([]byte, RootProof, error) {
	fields, err := unpack(evidenceArgs, raw)
	if err != nil {
		return nil, RootProof{}, err
	}
	p, err := DecodeRootProof(fields[1].([]byte))
	return raw[:AcceptedRecordBytes], p, err
}
