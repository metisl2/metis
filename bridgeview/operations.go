package bridgeview

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/protocol/bridge"
)

// Attempt distinguishes a reverted transaction and a successful skip from
// delivery or cancellation by the selected transaction.
type Attempt struct {
	Transaction, Block common.Hash
	Reverted           bool
	Outcome            *bridge.MessageResult
	Refunded           bool
	BlockEndResult     *bridge.MessageResult
	BlockEndDebit      *bridge.DebitStatus
}

var refundedEvent = crypto.Keccak256Hash([]byte("PrincipalRefunded(bytes32,address,uint256)"))

func logInReceipt(event *types.Log, receipt *types.Receipt) bool {
	return !event.Removed && event.BlockHash == receipt.BlockHash && event.TxHash == receipt.TxHash && event.TxIndex == receipt.TransactionIndex
}

// Attribute accepts only an already canonical receipt from the relevant
// chain. A matching log must be emitted by the approved Dispatcher.
func Attribute(receipt *types.Receipt, dispatcher common.Address, msg bridge.Message) (Attempt, error) {
	if receipt == nil || receipt.BlockHash == (common.Hash{}) || receipt.TxHash == (common.Hash{}) || receipt.Status > types.ReceiptStatusSuccessful {
		return Attempt{}, errors.New("invalid bridge receipt")
	}
	a := Attempt{Transaction: receipt.TxHash, Block: receipt.BlockHash, Reverted: receipt.Status == types.ReceiptStatusFailed}
	for _, event := range receipt.Logs {
		if event == nil || event.Address != dispatcher || len(event.Topics) < 2 || event.Topics[1] != msg.ID {
			continue
		}
		topic := event.Topics[0]
		if topic != bridge.ExecutedEvent && topic != bridge.CancelledEvent && topic != refundedEvent {
			continue
		}
		if a.Reverted || !logInReceipt(event, receipt) || a.Outcome != nil || a.Refunded {
			return Attempt{}, errors.New("inconsistent bridge event")
		}
		if topic == refundedEvent {
			if msg.MessageType != bridge.AssetTransferKind || len(event.Topics) != 3 || event.Topics[2] != common.BytesToHash(msg.Asset.RefundRecipient[:]) || len(event.Data) != 32 || common.Hash(event.Data) != common.BigToHash(msg.Asset.Amount) {
				return Attempt{}, errors.New("refund differs from original principal")
			}
			a.Refunded = true
			continue
		}
		outcome, err := bridge.DecodeOutcome(topic, event.Data)
		if err != nil || len(event.Topics) != 2 || !validResult(msg, outcome) {
			return Attempt{}, errors.New("invalid message outcome")
		}
		a.Outcome = &outcome
	}
	return a, nil
}

func validResult(msg bridge.Message, result bridge.MessageResult) bool {
	return !result.Code.IsCancelled() || msg.MessageType == bridge.AssetTransferKind && (result.Code != bridge.StatusCancelledByRetirement || msg.SourceNonce < result.Cutoff)
}

// Included blocks may change on reorganization. Recheck every receipt when
// reopening history, including successful receipts with no matching effect.
func canonicalReceipt(ctx context.Context, client *ethclient.Client, tx common.Hash) (*types.Receipt, error) {
	receipt, err := client.TransactionReceipt(ctx, tx)
	if err != nil {
		return nil, err
	}
	if receipt.TxHash != tx || receipt.BlockNumber == nil {
		return nil, errors.New("inconsistent transaction receipt")
	}
	header, err := client.HeaderByNumber(ctx, receipt.BlockNumber)
	if err != nil {
		return nil, err
	}
	if header.Hash() != receipt.BlockHash {
		return nil, errors.New("bridge transaction replaced")
	}
	return receipt, nil
}

// SourceMessage keeps occurrence and price outside the archived Envelope.
type SourceMessage struct {
	Message                    bridge.Message
	Block, Transaction         common.Hash
	TransactionIndex, LogIndex uint
	FeeVersion                 uint64
	FeeAmount                  *big.Int
}

// Messages returns every occurrence from one source transaction in log order.
// A caller selects by ID, including when payloads repeat.
func (v OutboxView) Messages(ctx context.Context, domain bridge.SourceDomain, tx common.Hash) ([]SourceMessage, error) {
	receipt, err := canonicalReceipt(ctx, v.Client, tx)
	if err != nil {
		return nil, err
	}
	return sourceMessages(receipt, v.Outbox, domain)
}

func sourceMessages(r *types.Receipt, outbox common.Address, d bridge.SourceDomain) ([]SourceMessage, error) {
	if r.Status != types.ReceiptStatusSuccessful {
		return nil, errors.New("source transaction reverted")
	}
	var messages []SourceMessage
	for _, l := range r.Logs {
		if l == nil || l.Address != outbox || len(l.Topics) == 0 || l.Topics[0] != bridge.MessageAppendedID {
			continue
		}
		if !logInReceipt(l, r) {
			return nil, errors.New("inconsistent source log")
		}
		a, _, raw, err := bridge.DecodeAppendLog(d, l.Topics, l.Data)
		if err != nil {
			return nil, err
		}
		if n := len(messages); n > 0 {
			last := messages[n-1]
			if l.Index <= last.LogIndex || a.SourceNonce != last.Message.SourceNonce+1 {
				return nil, errors.New("unexpected source log order or nonce")
			}
		}
		msg, _, err := bridge.DecodeMessage(d, a.SourceNonce, raw)
		if err != nil {
			return nil, err
		}
		messages = append(messages, SourceMessage{
			Message: msg, Block: l.BlockHash, Transaction: l.TxHash,
			TransactionIndex: l.TxIndex, LogIndex: l.Index, FeeVersion: a.FeeVersion, FeeAmount: a.FeeAmount,
		})
	}
	if len(messages) == 0 {
		return nil, errors.New("no messages from approved source Outbox")
	}
	return messages, nil
}

func (v DispatcherView) ConfirmedAttempt(ctx context.Context, tx common.Hash, msg bridge.Message) (Attempt, error) {
	receipt, err := canonicalReceipt(ctx, v.Client, tx)
	if err != nil {
		return Attempt{}, err
	}
	a, err := Attribute(receipt, v.Dispatcher, msg)
	if err != nil {
		return Attempt{}, err
	}
	v.Block = receipt.BlockHash
	end, err := v.Result(ctx, msg.ID)
	if err != nil {
		return Attempt{}, err
	}
	if a.Refunded || !validResult(msg, end) || a.Outcome != nil && *a.Outcome != end {
		return Attempt{}, errors.New("transaction outcome differs from destination result")
	}
	a.BlockEndResult = &end
	return a, nil
}

func (v OutboxView) ConfirmedRefund(ctx context.Context, dispatcher common.Address, tx common.Hash, msg bridge.Message) (Attempt, error) {
	if msg.MessageType != bridge.AssetTransferKind || dispatcher == (common.Address{}) {
		return Attempt{}, errors.New("expected an asset and approved source Dispatcher")
	}
	receipt, err := canonicalReceipt(ctx, v.Client, tx)
	if err != nil {
		return Attempt{}, err
	}
	a, err := Attribute(receipt, dispatcher, msg)
	if err != nil {
		return Attempt{}, err
	}
	v.Block = receipt.BlockHash
	end, err := v.Debit(ctx, msg.ID)
	if err != nil {
		return Attempt{}, err
	}
	if a.Outcome != nil || a.Refunded && end != bridge.DebitRefunded {
		return Attempt{}, errors.New("refund event differs from source debit")
	}
	a.BlockEndDebit = &end
	return a, nil
}

type History struct {
	Destination      []common.Hash
	Refunds          []common.Hash
	SourceDispatcher common.Address
}

type ProofReadiness struct {
	Member, CancellationCovered, RefundOpening bool
}

type Operations struct {
	Message                          bridge.Message
	Result                           bridge.MessageResult
	Debit                            *bridge.DebitStatus
	AvailableActions, WaitingReasons []string
	Attempts                         []Attempt
	Confirmation                     common.Hash
}

// Inspect uses the selected head for current status. Attempts are rechecked
// against their own blocks and never inferred from the status at that head.
func (v DispatcherView) Inspect(ctx context.Context, source OutboxView, msg bridge.Message, caller common.Address, ready ProofReadiness, history History) (Operations, error) {
	state, err := v.Delivery(ctx, msg)
	if err != nil {
		return Operations{}, err
	}
	o := Operations{Message: msg, Result: bridge.MessageResult{Code: state.Status, Cutoff: state.Cutoff}, Confirmation: v.Block}
	if msg.MessageType == bridge.AssetTransferKind {
		debit, err := source.Debit(ctx, msg.ID)
		if err != nil {
			return Operations{}, err
		}
		if debit == bridge.DebitNone || debit == bridge.DebitRefunded && !state.Status.IsCancelled() {
			return Operations{}, errors.New("inconsistent asset debit and destination result")
		}
		o.Debit = &debit
	}
	for _, hash := range history.Destination {
		a, err := v.ConfirmedAttempt(ctx, hash, msg)
		if err != nil {
			return Operations{}, err
		}
		o.Attempts = append(o.Attempts, a)
	}
	for _, hash := range history.Refunds {
		a, err := source.ConfirmedRefund(ctx, history.SourceDispatcher, hash, msg)
		if err != nil {
			return Operations{}, err
		}
		o.Attempts = append(o.Attempts, a)
	}
	o.derive(state, caller, ready)
	return o, nil
}

func (o *Operations) derive(state DeliveryState, caller common.Address, proof ProofReadiness) {
	if state.Status.IsTerminal() {
		if state.Status.IsCancelled() && o.Debit != nil && *o.Debit == bridge.DebitRecorded {
			switch {
			case !proof.CancellationCovered:
				o.WaitingReasons = []string{"refund-anchor"}
			case !proof.RefundOpening:
				o.WaitingReasons = []string{"refund-proof"}
			default:
				o.AvailableActions = []string{"refund"}
			}
		}
		return
	}
	if !proof.Member {
		o.WaitingReasons = append(o.WaitingReasons, "membership-proof")
	}
	if o.Message.MessageType == bridge.AssetTransferKind && proof.Member && (state.Retirement || o.Message.Asset.Recipient == caller) {
		o.AvailableActions = append(o.AvailableActions, "cancel")
	}
	if state.Retirement {
		return
	}
	switch {
	case state.Status == bridge.StatusDisabled:
		o.WaitingReasons = append(o.WaitingReasons, "disabled")
	case state.Paused:
		o.WaitingReasons = append(o.WaitingReasons, "paused")
	case state.MissingCode:
		o.WaitingReasons = append(o.WaitingReasons, "target-code")
	case proof.Member:
		o.AvailableActions = append(o.AvailableActions, "execute")
	}
}
