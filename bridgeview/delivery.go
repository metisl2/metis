package bridgeview

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/protocol/bridge"
)

// DispatcherView pins reads to one deployment and one block. Reopen at the
// current destination head before signing, independently of the source proof.
type DispatcherView struct {
	Client     *ethclient.Client
	Dispatcher common.Address
	Block      common.Hash
}

var (
	statusSelector        = abimethod.Selector("messageStatus(bytes32)")
	pausedSelector        = abimethod.Selector("deliveryPaused()")
	sendingPausedSelector = abimethod.Selector("sendingPaused()")
	cutoffSelector        = abimethod.Selector("retirementCutoff(bytes32,uint32)")
	paidSelector          = abimethod.Selector("refundPaid(bytes32)")
)

func readWord(ctx context.Context, client *ethclient.Client, address common.Address, block common.Hash, selector [4]byte, args []byte) (*big.Int, error) {
	result, err := client.CallContractAtHash(ctx, ethereum.CallMsg{To: &address, Data: append(selector[:], args...)}, block)
	if err != nil {
		return nil, err
	}
	if len(result) != common.HashLength {
		return nil, errors.New("invalid bridge response word")
	}
	return new(big.Int).SetBytes(result), nil
}

func (v DispatcherView) MessageStatus(ctx context.Context, id common.Hash) (bridge.MessageStatus, error) {
	word, err := v.word(ctx, statusSelector, id[:])
	if err != nil {
		return bridge.StatusNone, err
	}
	return bridge.DecodeMessageStatus(word)
}

func decodeFlag(word *big.Int, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	if word.BitLen() > 1 {
		return false, errors.New("invalid bridge flag")
	}
	return word.Sign() != 0, nil
}

// SendingPaused checks the source Hub or Outbox at the selected source block.
func SendingPaused(ctx context.Context, client *ethclient.Client, outbox common.Address, block common.Hash) (bool, error) {
	return decodeFlag(readWord(ctx, client, outbox, block, sendingPausedSelector, nil))
}

// DeliveryPaused reads the ordinary delivery switch independently of any message.
func (v DispatcherView) DeliveryPaused(ctx context.Context) (bool, error) {
	return decodeFlag(v.word(ctx, pausedSelector, nil))
}

func (v DispatcherView) word(ctx context.Context, selector [4]byte, args []byte) (*big.Int, error) {
	return readWord(ctx, v.Client, v.Dispatcher, v.Block, selector, args)
}

// RefundPaid reads the original source chain. A failed destination status
// alone never authorizes payment. PrepareRefund verifies the entitlement.
func (v DispatcherView) RefundPaid(ctx context.Context, id common.Hash) (bool, error) {
	return decodeFlag(v.word(ctx, paidSelector, id[:]))
}

func (v DispatcherView) RetiredBefore(ctx context.Context, asset bridge.AssetTransfer, nonce uint64) (bool, error) {
	version := common.BigToHash(new(big.Int).SetUint64(uint64(asset.MappingVersion)))
	cutoff, err := v.word(ctx, cutoffSelector, append(asset.AssetId[:], version[:]...))
	if err != nil {
		return false, err
	}
	if !cutoff.IsUint64() {
		return false, errors.New("invalid retirement cutoff")
	}
	return nonce < cutoff.Uint64(), nil
}

// DeliveryState distinguishes a reversible wait from an irreversible result.
// Retirement allows creation of a refund entitlement even while restricted.
type DeliveryState struct {
	Status                          bridge.MessageStatus
	Retirement, Paused, MissingCode bool
}

// Delivery checks an authenticated source message decoded by bridge.DecodeMessage.
// Failed is final for both kinds. Only an asset may have a refund entitlement.
func (v DispatcherView) Delivery(ctx context.Context, msg bridge.Message) (DeliveryState, error) {
	status, err := v.MessageStatus(ctx, msg.ID)
	state := DeliveryState{Status: status}
	if err != nil || status.IsTerminal() {
		return state, err
	}
	isAsset := msg.MessageType == bridge.AssetTransferKind
	if isAsset {
		state.Retirement, err = v.RetiredBefore(ctx, msg.Asset, msg.SourceNonce)
		if err != nil || state.Retirement {
			return state, err
		}
	}
	if status == bridge.StatusDisabled {
		return state, nil
	}
	state.Paused, err = v.DeliveryPaused(ctx)
	if err != nil || state.Paused || isAsset {
		return state, err
	}
	code, err := v.Client.CodeAtHash(ctx, msg.GenericTarget, v.Block)
	if err != nil {
		return state, err
	}
	// Match GenericDelivery._executable, which follows only EIP-7702.
	if addr, ok := types.ParseDelegationForFork(code, false); ok {
		code, err = v.Client.CodeAtHash(ctx, addr, v.Block)
		if err != nil {
			return state, err
		}
	}
	state.MissingCode = len(code) == 0
	return state, nil
}

// PrincipalRefund is an observed entitlement, not authorization to spend.
// An unpaid entitlement still needs a usable remote proof on the source chain.
type PrincipalRefund struct {
	Terms bridge.RefundEntitlement
	Paid  bool
}

// InspectRefund checks a candidate against the destination failure and
// entitlement at one block and the paid bit at the selected source block.
// The caller pins the approved Dispatchers for the original direction.
func (v DispatcherView) InspectRefund(ctx context.Context, source DispatcherView, direction uint8, id common.Hash, candidate bridge.RefundCandidate) (PrincipalRefund, error) {
	terms, err := candidate.Decode(v.Dispatcher, direction, id)
	if err != nil {
		return PrincipalRefund{}, err
	}
	status, err := v.MessageStatus(ctx, id)
	if err != nil {
		return PrincipalRefund{}, err
	}
	if status != bridge.StatusFailed {
		return PrincipalRefund{}, errors.New("asset has not failed on the destination")
	}
	commitment, err := terms.Commitment()
	if err != nil {
		return PrincipalRefund{}, err
	}
	word, err := v.Client.StorageAtHash(ctx, v.Dispatcher, terms.Slots()[1], v.Block)
	if err != nil {
		return PrincipalRefund{}, err
	}
	if !bytes.Equal(word, commitment[:]) {
		return PrincipalRefund{}, errors.New("missing or mismatched refund commitment")
	}
	paid, err := source.RefundPaid(ctx, id)
	if err != nil {
		return PrincipalRefund{}, err
	}
	return PrincipalRefund{Terms: terms, Paid: paid}, nil
}
