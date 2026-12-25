package bridge

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func DecodeRootAuthentication(raw []byte) (bool, common.Hash, error) {
	if len(raw) != common.HashLength {
		return false, common.Hash{}, errors.New("invalid root proof digest")
	}
	h := common.Hash(raw)
	return h != (common.Hash{}), h, nil
}

// RootProof opens the specified Ethereum Settlement endpoint.

type RootProof struct {
	Height        uint64
	AcceptedID    common.Hash
	OutboxAccount [][]byte
	Tree          TreeProof
}
type TreeProof struct{ Count, Root [][]byte }

var path = abi.Argument{Type: abiType("bytes[]")}
var historicalArgs = abi.Arguments{nonceArg, word, path, path, path}

func (p RootProof) EncodeABI() ([]byte, error) {
	if p.Height == 0 || p.AcceptedID == (common.Hash{}) {
		return nil, errors.New("missing accepted endpoint")
	}
	if len(p.OutboxAccount) == 0 {
		if len(p.Tree.Count)+len(p.Tree.Root) != 0 {
			return nil, errors.New("extra storage paths")
		}
		return historicalArgs[:2].Pack(p.Height, p.AcceptedID)
	}
	if len(p.Tree.Count) == 0 {
		return nil, errors.New("missing header proof")
	}
	return historicalArgs.Pack(p.Height, p.AcceptedID, p.OutboxAccount, p.Tree.Count, p.Tree.Root)
}
func AppliedProof(origin common.Hash, account, header, tail [][]byte) ([]byte, error) {
	if origin == (common.Hash{}) || len(account) == 0 || len(header) == 0 {
		return nil, errors.New("missing applied proof")
	}
	return (abi.Arguments{word, path, path, path}).Pack(origin, account, header, tail)
}
func DecodeRootProof(raw []byte) (RootProof, error) {
	args := historicalArgs
	if len(raw) == 64 {
		args = args[:2]
	}
	v, err := unpack(args, raw)
	if err != nil {
		return RootProof{}, err
	}
	p := RootProof{Height: v[0].(uint64), AcceptedID: v[1].([32]byte)}
	if len(args) > 2 {
		p.OutboxAccount = v[2].([][]byte)
		p.Tree = TreeProof{v[3].([][]byte), v[4].([][]byte)}
	}
	canonical, err := p.EncodeABI()
	if err != nil || !bytes.Equal(canonical, raw) {
		return RootProof{}, errors.New("invalid root proof")
	}
	return p, nil
}

// ABIByteSlices adapts RPC hex values to the concrete bytes[] type
// required by the ABI encoder without copying the backing data.
func ABIByteSlices(values []hexutil.Bytes) [][]byte {
	out := make([][]byte, len(values))
	for i, b := range values {
		out[i] = b
	}
	return out
}

func encodeDelivery(name string, args abi.Arguments, values ...any) ([]byte, error) {
	raw, err := args.Pack(values...)
	if err != nil {
		return nil, err
	}
	method := abi.NewMethod(name, name, abi.Function, "nonpayable", false, false, args, nil)
	return append(method.ID, raw...), nil
}
