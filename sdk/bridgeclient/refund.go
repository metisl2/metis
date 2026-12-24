package bridgeclient

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

type Refund struct {
	Transaction
	Recipient common.Address
	Amount    *big.Int
}

// PrepareRefund opens an E→M cancellation at an explicitly selected Accepted.
// The candidate may come from a receipt index or the original logs. It is
// only a hint. Simulate the actual L1 payment, including the source debit,
// before returning a signable transaction. No message root is required.
func (v *ExecutionView) PrepareRefund(ctx context.Context, metis *ethclient.Client, height uint64, accepted, id common.Hash, candidate bridge.RefundCandidate) (Refund, error) {
	_, dispatcher := v.image.RefundDispatchers()
	_, domain, _, ok := v.image.HubProfile()
	if !ok {
		return Refund{}, errors.New("missing source")
	}
	result, err := candidate.Decode(dispatcher, domain, id)
	if err != nil {
		return Refund{}, err
	}
	post, found, err := v.cut.Record(ctx, v.el, height)
	if err != nil {
		return Refund{}, err
	}
	if found != accepted || post.H != height {
		return Refund{}, errors.New("accepted refund endpoint replaced")
	}
	if post.E < candidate.TargetNumber {
		return Refund{}, errors.New("accepted endpoint precedes cancellation")
	}
	header, err := metis.HeaderByHash(ctx, post.ExecutionHash)
	if err != nil {
		return Refund{}, err
	}
	if header.Hash() != post.ExecutionHash || header.Root != post.ExecutionRoot || !header.Number.IsUint64() || header.Number.Uint64() != post.E {
		return Refund{}, errors.New("historical Metis block differs from Accepted refund endpoint")
	}
	opening, proven, err := openRefund(ctx, metis, dispatcher, v.image.CodeHashes()[dispatcher], post.ExecutionHash, post.ExecutionRoot, id, candidate.SourceNonce)
	if err != nil {
		return Refund{}, err
	}
	if proven != result {
		return Refund{}, errors.New("cancellation slot differs from source position")
	}
	e, terms, _, err := bridge.DecodeAsset(domain, candidate.SourceNonce, candidate.Envelope)
	if err != nil {
		return Refund{}, err
	}
	data, err := bridge.RefundCalldata(domain.Direction, candidate.SourceNonce, e, height, accepted, opening)
	if err != nil {
		return Refund{}, err
	}

	if _, err := v.call(ctx, v.dispatcher, data); err != nil {
		return Refund{}, fmt.Errorf("simulate Ethereum refund: %w", err)
	}
	tx, err := v.transaction(ctx, data)
	if err != nil {
		return Refund{}, err
	}
	return Refund{Transaction: tx, Recipient: terms.RefundRecipient, Amount: terms.Amount}, nil
}

// RefundRequest requires the original asset and its position, independent of
// cancellation logs. Only Ethereum payments need an Accepted endpoint.
type RefundRequest struct {
	Direction   uint8
	SourceNonce uint64
	Envelope    []byte
	MessageID   common.Hash
	Height      uint64
	AcceptedID  common.Hash
}

type RefundPlan struct {
	ActionPlan
	Recipient    common.Address
	Amount       *big.Int
	Cancellation bridge.MessageResult
}

func (w Wallet) PrepareRefund(ctx context.Context, payer common.Address, terms Terms, request RefundRequest) (RefundPlan, error) {
	var plan RefundPlan
	if err := terms.validate(payer); err != nil {
		return plan, err
	}
	view, err := w.pin(ctx, request.Direction)
	if err != nil {
		return plan, err
	}
	e, a, ids, err := bridge.DecodeAsset(view.domain, request.SourceNonce, request.Envelope)
	if err != nil || ids.MessageID != request.MessageID {
		return plan, errors.New("wrong original asset or source position")
	}
	eth, metis := w.Network.RefundDispatchers()
	var block, state, anchor, codeHash common.Hash
	var dispatcher common.Address
	var target *ethclient.Client
	if request.Direction == bridge.EthereumToMetis {
		if request.Height == 0 || request.AcceptedID == (common.Hash{}) {
			return plan, errors.New("missing Accepted endpoint")
		}
		route, _ := w.Network.AcceptedRoute()
		cut := settlementview.View{AcceptedRoute: route, ExecutionHead: view.block}
		if err := cut.VerifyDispatcher(ctx, w.Ethereum, w.Network, view.block.Hash()); err != nil {
			return plan, err
		}
		post, found, err := cut.Record(ctx, w.Ethereum, request.Height)
		if err != nil {
			return plan, err
		}
		if found != request.AcceptedID || post.H != request.Height {
			return plan, errors.New("accepted refund endpoint replaced")
		}
		target, dispatcher, codeHash = w.Metis, metis, w.Network.CodeHashes()[metis]
		block, state, anchor = post.ExecutionHash, post.ExecutionRoot, found
	} else {
		if request.Height != 0 || request.AcceptedID != (common.Hash{}) {
			return plan, errors.New("unexpected Accepted endpoint for Metis payment")
		}
		origin, err := view.applied(ctx)
		if err != nil {
			return plan, err
		}
		target, dispatcher, codeHash = w.Ethereum, eth.Account, eth.CodeHash
		block, state, anchor = origin.hash, origin.state, origin.id
	}
	opening, outcome, err := openRefund(ctx, target, dispatcher, codeHash, block, state, request.MessageID, request.SourceNonce)
	if err != nil {
		return plan, err
	}
	data, err := bridge.RefundCalldata(request.Direction, request.SourceNonce, e, request.Height, anchor, opening)
	if err != nil {
		return plan, err
	}
	action, err := view.finish(ctx, payer, view.dispatcher, new(big.Int), data, terms)
	if err != nil {
		return plan, fmt.Errorf("simulate refund: %w", err)
	}
	action.MessageIDs = []common.Hash{request.MessageID}
	return RefundPlan{action, a.RefundRecipient, a.Amount, outcome}, nil
}

func openRefund(ctx context.Context, target *ethclient.Client, dispatcher common.Address, codeHash, block, state, id common.Hash, nonce uint64) (bridge.StateOpening, bridge.MessageResult, error) {
	var empty bridge.StateOpening
	var result bridge.MessageResult
	if target == nil {
		return empty, result, errors.New("missing remote state provider")
	}
	key := bridge.MessageStatusSlot(id)
	at := rpc.BlockNumberOrHashWithHash(block, true)
	var opening checkpoint.AccountOpening
	if err := target.Client().CallContext(ctx, &opening, "eth_getProof", dispatcher, []common.Hash{key}, at); err != nil {
		return empty, result, err
	}
	if len(opening.StorageProof) != 1 || opening.StorageProof[0].Key != key {
		return empty, result, errors.New("missing or duplicate cancellation slot")
	}
	account, err := opening.Open(state, dispatcher)
	if err != nil || account == nil || account.CodeHash != codeHash {
		return empty, result, errors.New("unexpected historical dispatcher")
	}
	result, err = bridge.DecodeResult(account.Words[key].Big())
	if err != nil || !result.Code.IsCancelled() || result.Code == bridge.StatusCancelledByRetirement && nonce >= result.Cutoff {
		return empty, result, errors.New("authenticated result does not cancel this position")
	}
	return bridge.StateOpening{Account: bridge.ABIByteSlices(opening.AccountProof), Value: bridge.ABIByteSlices(opening.StorageProof[0].Proof)}, result, nil
}
