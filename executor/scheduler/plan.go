// Package scheduler verifies message openings across historical roots and
// persists the scheduling and settlement state of each L2 delivery.
package scheduler

import (
	"bytes"
	"errors"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/protocol/bridge"
)

const ExecuteSignature = "execute((bytes32,bytes32,uint32,uint64,uint64,uint64,uint64,uint64,bytes32),(bytes32,bytes[],(bytes[],bytes[])),bytes,bytes32[])"

const ExecuteRangeSignature = "executeRange((bytes32,bytes32,uint32,uint64,uint64,uint64,uint64,uint64,bytes32),(bytes32,bytes[],(bytes[],bytes[])),bytes[],bytes32[])"

type Prepared struct {
	To    common.Address
	Data  hexutil.Bytes
	Value hexutil.Big
}

type Message struct {
	bridge.Envelope
	ID, OutboxID  common.Hash
	GenericTarget common.Address
	Asset         bridge.AssetTransfer
}

// Decode verifies the encoded intent and leaf against its stated root. The
// dispatcher authenticates the source root by historical proof or root cache.
func Decode(method abi.Method, domain bridge.SourceDomain, dispatcher common.Address, call Prepared, assetServiceGas uint64) (Message, error) {
	if method.Sig != ExecuteSignature || domain.Direction != bridge.EthereumToMetis || call.To != dispatcher || call.Value.ToInt().Sign() != 0 || !bytes.HasPrefix(call.Data, method.ID) {
		return Message{}, errors.New("expected Ethereum-to-Metis dispatcher execute call")
	}
	args, err := method.Inputs.Unpack(call.Data[len(method.ID):])
	if err != nil {
		return Message{}, err
	}
	canonical, err := method.Inputs.Pack(args...)
	if err != nil || !bytes.Equal(canonical, call.Data[len(method.ID):]) {
		return Message{}, errors.New("noncanonical dispatcher calldata")
	}
	root := abi.ConvertType(args[0], new(bridge.RootTuple)).(*bridge.RootTuple).Identity()
	if err := validateRoot(root, domain); err != nil {
		return Message{}, err
	}
	raw := args[2].([]byte)
	msg, leaf, err := DecodeMessage(domain, raw, assetServiceGas)
	if err != nil {
		return Message{}, err
	}
	siblings := args[3].([][32]byte)
	if len(siblings) != imt.Depth || msg.SourceNonce < root.EpochStartNonce {
		return Message{}, errors.New("invalid historical opening")
	}
	var proof [imt.Depth]common.Hash
	for i := range siblings {
		proof[i] = siblings[i]
	}
	if !imt.Verify(root.Root, leaf, root.EpochCount, msg.SourceNonce-root.EpochStartNonce, proof) {
		return Message{}, errors.New("proof does not open the execution message")
	}
	return msg, nil
}

func DecodeMessage(domain bridge.SourceDomain, raw []byte, assetServiceGas uint64) (Message, common.Hash, error) {
	envelope, generic, ids, err := bridge.DecodeGeneric(domain, raw)
	var target common.Address
	var asset bridge.AssetTransfer
	if err == nil {
		target = generic.Target
	} else {
		envelope, asset, ids, err = bridge.DecodeAsset(domain, raw, assetServiceGas)
		if err != nil {
			return Message{}, common.Hash{}, fmt.Errorf("invalid execution envelope: %w", err)
		}
	}
	return Message{Envelope: envelope, ID: ids.MessageID, OutboxID: domain.OutboxInstanceId, GenericTarget: target, Asset: asset}, ids.Leaf, nil
}

// DecodeRange binds a range's ordered canonical envelopes to one historical root.
func DecodeRange(method abi.Method, domain bridge.SourceDomain, dispatcher common.Address, call Prepared) ([]Message, error) {
	if method.Sig != ExecuteRangeSignature || domain.Direction != bridge.EthereumToMetis || call.To != dispatcher || call.Value.ToInt().Sign() != 0 || !bytes.HasPrefix(call.Data, method.ID) {
		return nil, errors.New("unexpected dispatcher range call")
	}
	input := call.Data[len(method.ID):]
	args, err := method.Inputs.Unpack(input)
	if err != nil {
		return nil, err
	}
	canonical, err := method.Inputs.Pack(args...)
	if err != nil || !bytes.Equal(canonical, input) {
		return nil, errors.New("noncanonical dispatcher range")
	}
	root := abi.ConvertType(args[0], new(bridge.RootTuple)).(*bridge.RootTuple).Identity()
	return decodeRange(root, domain, args[2].([][]byte), args[3].([][32]byte))
}
func decodeRange(root bridge.RootIdentity, domain bridge.SourceDomain, raws [][]byte, nodes [][32]byte) ([]Message, error) {
	if domain.Direction != bridge.EthereumToMetis {
		return nil, errors.New("wrong batch direction")
	}
	if err := validateRoot(root, domain); err != nil {
		return nil, err
	}
	if len(raws) == 0 || uint64(len(raws)) > root.EpochCount {
		return nil, errors.New("empty or oversized range")
	}
	messages := make([]Message, len(raws))
	leaves := make([]common.Hash, len(raws))
	for i, raw := range raws {
		env, _, err := bridge.DecodeAppended(domain, raw)
		if err != nil {
			return nil, err
		}
		messages[i], leaves[i], err = DecodeMessage(domain, raw, env.SourceFee.ServiceGasUnits)
		if err != nil {
			return nil, err
		}
		if i > 0 && (messages[i-1].SourceNonce == math.MaxUint64 || env.SourceNonce != messages[i-1].SourceNonce+1) {
			return nil, errors.New("range source nonces are not consecutive")
		}
	}
	aux := make([]common.Hash, len(nodes))
	for i := range nodes {
		aux[i] = nodes[i]
	}
	first := messages[0].SourceNonce
	if first < root.EpochStartNonce || !imt.VerifyRange(root.Root, root.EpochCount, first-root.EpochStartNonce, leaves, aux) {
		return nil, errors.New("proof does not open the range")
	}
	return messages, nil
}

func validateRoot(root bridge.RootIdentity, domain bridge.SourceDomain) error {
	domainID, err := domain.Hash()
	if err != nil {
		return err
	}
	if root.SourceDomain != domainID || root.OutboxInstanceId != domain.OutboxInstanceId || root.BridgeVersion != domain.BridgeVersion {
		return errors.New("wrong source instance")
	}
	return root.Validate()
}
