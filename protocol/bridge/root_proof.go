package bridge

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/abimethod"
)

var authenticatedRootsSelector = abimethod.Selector("authenticatedRoots(bytes32)")

// RootAuthenticationCall reads a complete RootIdentityID on either Dispatcher.
func RootAuthenticationCall(id common.Hash) []byte {
	return append(authenticatedRootsSelector[:], id[:]...)
}

// DecodeRootAuthentication decodes the canonical (bool, bytes32) cache entry.
func DecodeRootAuthentication(raw []byte) (bool, common.Hash, error) {
	if len(raw) != 2*common.HashLength || !bytes.Equal(raw[:31], make([]byte, 31)) || raw[31] > 1 {
		return false, common.Hash{}, errors.New("invalid Dispatcher root cache response")
	}
	return raw[31] == 1, common.Hash(raw[32:]), nil
}

// RootProof is the single dynamic tuple supplied to L1BridgeDispatcher.
type RootProof struct {
	Height        uint64
	AcceptedID    common.Hash
	OutboxAccount [][]byte
	Tree          TreeProof
}
type TreeProof struct{ Count, Root [][]byte }

var rootProofABI = abi.Arguments{{Type: abiType("tuple",
	field("height", "uint64"), field("acceptedID", "bytes32"), field("outboxAccount", "bytes[]"),
	abi.ArgumentMarshaling{Name: "tree", Type: "tuple", Components: []abi.ArgumentMarshaling{{Name: "count", Type: "bytes[]"}, {Name: "root", Type: "bytes[]"}}},
)}}

func (p RootProof) EncodeABI() ([]byte, error) { return rootProofABI.Pack(p) }
func DecodeRootProof(raw []byte) (RootProof, error) {
	values, err := rootProofABI.Unpack(raw)
	if err != nil {
		return RootProof{}, err
	}
	p := *abi.ConvertType(values[0], new(RootProof)).(*RootProof)
	canonical, err := p.EncodeABI()
	if err != nil || !bytes.Equal(raw, canonical) {
		return RootProof{}, errors.New("noncanonical RootProof")
	}
	return p, nil
}

// ExecuteMessagesMethod is shared by both Dispatchers. The bytes for a
// previously uncached root depend on the direction of the message.
func ExecuteMessagesMethod() abi.Method {
	roots := abi.ArgumentMarshaling{Name: "roots", Type: "tuple[]", Components: []abi.ArgumentMarshaling{
		{Name: "identity", Type: "tuple", Components: rootFields},
		field("authenticationEvidence", "bytes"),
	}}
	ranges := abi.ArgumentMarshaling{Name: "ranges", Type: "tuple[]", Components: []abi.ArgumentMarshaling{
		field("rootIndex", "uint32"), field("startNonce", "uint64"), field("envelopes", "bytes[]"), field("auxiliaryHashes", "bytes32[]"),
	}}
	args := abi.Arguments{{Type: abiType("tuple", roots, ranges)}}
	return abi.NewMethod("executeMessages", "executeMessages", abi.Function, "nonpayable", false, false, args, nil)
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

// ExecutionCalldata builds the direct Ethereum Dispatcher entry point.
func (p RootProof) ExecutionCalldata(root RootIdentity, envelopes []hexutil.Bytes, aux []common.Hash) ([]byte, error) {
	if len(envelopes) == 1 {
		return p.single("execute", root, envelopes[0], aux)
	}
	if len(envelopes) == 0 {
		return nil, errors.New("invalid message range")
	}
	args := abi.Arguments{rootArgs[1], rootProofABI[0], {Type: abiType("bytes[]")}, {Type: abiType("bytes32[]")}}
	return encodeDelivery("executeRange", args, root, p, ABIByteSlices(envelopes), aux)
}

// ProtectedGenericCalldata selects the atomic Generic entry point on Ethereum.
func (p RootProof) ProtectedGenericCalldata(root RootIdentity, canonical hexutil.Bytes, aux []common.Hash) ([]byte, error) {
	return p.single("executeGenericOrRevert", root, canonical, aux)
}

func (p RootProof) single(name string, root RootIdentity, envelope hexutil.Bytes, aux []common.Hash) ([]byte, error) {
	args := abi.Arguments{rootArgs[1], rootProofABI[0], rawBytes, {Type: abiType("bytes32[]")}}
	return encodeDelivery(name, args, root, p, []byte(envelope), aux)
}

func encodeDelivery(name string, args abi.Arguments, values ...any) ([]byte, error) {
	raw, err := args.Pack(values...)
	if err != nil {
		return nil, err
	}
	method := abi.NewMethod(name, name, abi.Function, "nonpayable", false, false, args, nil)
	return append(method.ID, raw...), nil
}
