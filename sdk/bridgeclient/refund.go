package bridgeclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

type Refund struct {
	Transaction
	Recipient common.Address
	Amount    *big.Int
}

// PrincipalRefund is an observed entitlement, not authorization to spend.
// An unpaid entitlement still needs a usable remote proof on the source chain.
type PrincipalRefund struct {
	Terms bridge.RefundEntitlement
	Paid  bool
}

func decodeCandidate(dispatcher common.Address, direction uint8, id common.Hash, candidate indexer.RefundCandidate) (bridge.RefundEntitlement, error) {
	if candidate.Dispatcher != dispatcher || candidate.MessageID != id {
		return bridge.RefundEntitlement{}, errors.New("refund candidate differs from requested message or dispatcher")
	}
	return bridge.DecodeRefund(direction, id, candidate.Envelope, candidate.EventData)
}

// InspectRefund checks a candidate against the destination failure and
// entitlement at one block and the paid bit at the selected source block.
// The caller pins the approved Dispatchers for the original direction.
func (v DispatcherView) InspectRefund(ctx context.Context, source DispatcherView, direction uint8, id common.Hash, candidate indexer.RefundCandidate) (PrincipalRefund, error) {
	terms, err := decodeCandidate(v.Dispatcher, direction, id, candidate)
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

// PrepareRefund opens an E→M failure at an explicitly selected Accepted.
// The candidate may come from a receipt index or the original logs. It is
// only a hint. Simulate the actual L1 payment, including the paid bit,
// before returning a signable transaction. No message root is required.
func (v *ExecutionView) PrepareRefund(ctx context.Context, metis *ethclient.Client, height uint64, accepted, id common.Hash, candidate indexer.RefundCandidate) (Refund, error) {
	_, dispatcher := v.image.RefundDispatchers()
	terms, err := decodeCandidate(dispatcher, bridge.EthereumToMetis, id, candidate)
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
		return Refund{}, errors.New("accepted endpoint precedes refund entitlement")
	}
	header, err := metis.HeaderByHash(ctx, post.ExecutionHash)
	if err != nil {
		return Refund{}, err
	}
	if header.Hash() != post.ExecutionHash || header.Root != post.ExecutionRoot || !header.Number.IsUint64() || header.Number.Uint64() != post.E {
		return Refund{}, errors.New("historical Metis block differs from Accepted refund endpoint")
	}
	keys := terms.Slots()
	at := rpc.BlockNumberOrHashWithHash(post.ExecutionHash, true)
	var opening checkpoint.AccountOpening
	if err := metis.Client().CallContext(ctx, &opening, "eth_getProof", dispatcher, keys, at); err != nil {
		return Refund{}, err
	}
	var proof bridge.EntitlementProof
	for _, slot := range opening.StorageProof {
		switch slot.Key {
		case keys[0]:
			proof.Terminal = bridge.ABIByteSlices(slot.Proof)
		case keys[1]:
			proof.Entitlement = bridge.ABIByteSlices(slot.Proof)
		}
	}
	if len(opening.AccountProof) == 0 || len(proof.Terminal) == 0 || len(proof.Entitlement) == 0 {
		return Refund{}, errors.New("missing Metis refund opening")
	}
	data, err := terms.EthereumCalldata(candidate.Envelope, height, accepted, bridge.ABIByteSlices(opening.AccountProof), proof)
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
