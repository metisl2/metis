package bridgeview

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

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
	statusSelector = abimethod.Selector("result(bytes32)")
	pausedSelector = abimethod.Selector("paused()")

	cutoffSelector = abimethod.Selector("receiveRoute(bytes32,bytes32)")
	debitSelector  = abimethod.Selector("debit(bytes32)")
	targetSelector = abimethod.Selector("isExecutableTarget(address)")
)

// Pin both the hash and its canonical membership. CallContractAtHash permits
// a retained orphan, including a previously confirmed destination result.
func readCanonical(ctx context.Context, client *ethclient.Client, address common.Address, block common.Hash, selector [4]byte, args []byte) ([]byte, error) {
	call := struct {
		To    common.Address `json:"to"`
		Input hexutil.Bytes  `json:"input"`
	}{address, append(selector[:], args...)}
	var result hexutil.Bytes
	err := client.Client().CallContext(ctx, &result, "eth_call", call, rpc.BlockNumberOrHashWithHash(block, true))
	return result, err
}

func readWord(ctx context.Context, client *ethclient.Client, address common.Address, block common.Hash, selector [4]byte, args []byte) (*big.Int, error) {
	result, err := readCanonical(ctx, client, address, block, selector, args)
	if err != nil {
		return nil, err
	}
	if len(result) != common.HashLength {
		return nil, errors.New("invalid bridge response word")
	}
	return new(big.Int).SetBytes(result), nil
}

func (v DispatcherView) pair(ctx context.Context, selector [4]byte, args []byte) (uint8, uint64, error) {
	data, err := readCanonical(ctx, v.Client, v.Dispatcher, v.Block, selector, args)
	if err != nil {
		return 0, 0, err
	}
	if len(data) != 64 || new(big.Int).SetBytes(data[:32]).BitLen() > 8 || !new(big.Int).SetBytes(data[32:]).IsUint64() {
		return 0, 0, errors.New("invalid status and cutoff")
	}
	return data[31], new(big.Int).SetBytes(data[32:]).Uint64(), nil
}
func (v DispatcherView) Result(ctx context.Context, id common.Hash) (bridge.MessageResult, error) {
	code, cutoff, err := v.pair(ctx, statusSelector, id[:])
	if err != nil {
		return bridge.MessageResult{}, err
	}
	word := new(big.Int).Lsh(new(big.Int).SetUint64(cutoff), 8)
	return bridge.DecodeResult(word.Or(word, new(big.Int).SetUint64(uint64(code))))
}

func (v DispatcherView) MessageStatus(ctx context.Context, id common.Hash) (bridge.MessageStatus, error) {
	r, err := v.Result(ctx, id)
	return r.Code, err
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
	return decodeFlag(readWord(ctx, client, outbox, block, pausedSelector, nil))
}

// DeliveryPaused reads the ordinary delivery switch independently of any message.
func (v DispatcherView) DeliveryPaused(ctx context.Context) (bool, error) {
	return decodeFlag(v.word(ctx, pausedSelector, nil))
}

func (v DispatcherView) word(ctx context.Context, selector [4]byte, args []byte) (*big.Int, error) {
	return readWord(ctx, v.Client, v.Dispatcher, v.Block, selector, args)
}

type OutboxView struct {
	Client *ethclient.Client
	Outbox common.Address
	Block  common.Hash
}

func (v OutboxView) Debit(ctx context.Context, id common.Hash) (bridge.DebitStatus, error) {
	n, err := readWord(ctx, v.Client, v.Outbox, v.Block, debitSelector, id[:])
	if err != nil {
		return 0, err
	}
	word := n.Uint64()
	if n.BitLen() > 2 || word > 2 {
		return 0, errors.New("invalid debit status")
	}
	return bridge.DebitStatus(word), nil
}

type receiveRoute struct {
	status uint8
	cutoff uint64
}

func (v DispatcherView) receiveRoute(ctx context.Context, msg bridge.Message) (receiveRoute, error) {
	args := append(msg.SourceDomain[:], msg.Asset.MappingCommitment[:]...)
	status, cutoff, err := v.pair(ctx, cutoffSelector, args)
	return receiveRoute{status, cutoff}, err
}

func (route receiveRoute) retiredBefore(nonce uint64) (bool, error) {
	switch {
	case route.status == 1 && route.cutoff == 0:
		return false, nil
	case route.status == 2 && nonce < route.cutoff:
		return true, nil
	default:
		return false, errors.New("unprepared route or invalid retirement boundary")
	}
}

func (v DispatcherView) RetiredBefore(ctx context.Context, msg bridge.Message) (bool, error) {
	route, err := v.receiveRoute(ctx, msg)
	if err != nil {
		return false, err
	}
	return route.retiredBefore(msg.SourceNonce)
}

// DeliveryState distinguishes a reversible wait from an irreversible result.
// Retirement permits cancellation even while restricted.
type DeliveryState struct {
	Status                          bridge.MessageStatus
	Cutoff                          uint64
	Retirement, Paused, MissingCode bool
}

// Delivery checks an authenticated source message decoded by bridge.DecodeMessage.
func (v DispatcherView) Delivery(ctx context.Context, msg bridge.Message) (DeliveryState, error) {
	return v.NewDeliveryBatch().Delivery(ctx, msg)
}

type routeKey struct {
	source, mapping common.Hash
}

// DeliveryBatch shares control reads only for one sequential inspection at
// one canonical block. It never caches a message's execution result.
type DeliveryBatch struct {
	view   DispatcherView
	routes map[routeKey]receiveRoute
	paused *bool
}

func (v DispatcherView) NewDeliveryBatch() *DeliveryBatch {
	return &DeliveryBatch{view: v, routes: make(map[routeKey]receiveRoute)}
}

func (b *DeliveryBatch) Delivery(ctx context.Context, msg bridge.Message) (DeliveryState, error) {
	v := b.view
	result, err := v.Result(ctx, msg.ID)
	if err == nil && !validResult(msg, result) {
		return DeliveryState{}, errors.New("impossible result for source message")
	}
	status := result.Code
	state := DeliveryState{Status: status, Cutoff: result.Cutoff}
	if err != nil || status.IsTerminal() {
		return state, err
	}
	isAsset := msg.MessageType == bridge.AssetTransferKind
	if isAsset {
		key := routeKey{msg.SourceDomain, msg.Asset.MappingCommitment}
		route, found := b.routes[key]
		if !found {
			route, err = v.receiveRoute(ctx, msg)
			if err != nil {
				return state, err
			}
			b.routes[key] = route
		}
		state.Retirement, err = route.retiredBefore(msg.SourceNonce)
		if err != nil || state.Retirement {
			return state, err
		}
	}
	if status == bridge.StatusDisabled {
		return state, nil
	}
	if b.paused == nil {
		paused, err := v.DeliveryPaused(ctx)
		if err != nil {
			return state, err
		}
		b.paused = &paused
	}
	state.Paused = *b.paused
	if state.Paused || isAsset {
		return state, nil
	}
	target := common.BytesToHash(msg.GenericTarget[:])
	executable, err := decodeFlag(v.word(ctx, targetSelector, target[:]))
	state.MissingCode = !executable
	return state, err
}

type PrincipalRefund struct {
	Terms  bridge.AssetTransfer
	Result bridge.MessageResult
	Paid   bool
}

// InspectRefund checks a destination cancellation and the corresponding
// source debit. Both blocks must belong to the approved deployment.
func (v DispatcherView) InspectRefund(ctx context.Context, source OutboxView, domain bridge.SourceDomain, id common.Hash, c bridge.RefundCandidate) (PrincipalRefund, error) {
	expected, err := c.Decode(v.Dispatcher, domain, id)
	if err != nil {
		return PrincipalRefund{}, err
	}
	result, err := v.Result(ctx, id)
	if err != nil {
		return PrincipalRefund{}, err
	}
	if result != expected {
		return PrincipalRefund{}, errors.New("unexpected cancellation result")
	}
	debit, err := source.Debit(ctx, id)
	if err != nil {
		return PrincipalRefund{}, err
	}
	if debit == bridge.DebitNone {
		return PrincipalRefund{}, errors.New("missing source debit")
	}
	_, asset, _, err := bridge.DecodeAsset(domain, c.SourceNonce, c.Envelope)
	return PrincipalRefund{asset, result, debit == bridge.DebitRefunded}, err
}
