package bridgeclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/bridgeview"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
)

// Wallet builds unsigned transactions on the selected chain. Use a new
// preparation after approval or any change of account, head or payment terms.
type Wallet struct {
	Network         *genesis.Image
	Ethereum, Metis *ethclient.Client
}

type ActionPlan struct {
	Payer                  common.Address
	Block                  common.Hash
	Transaction            *types.Transaction
	ExecutionBudget, DAFee *big.Int
	Quote                  *bridge.Quote
	Approval               bool
	MessageIDs             []common.Hash
}

type walletView struct {
	client                       *ethclient.Client
	profile                      genesis.GenericBridge
	domain                       bridge.SourceDomain
	block                        *types.Header
	head                         *protocol.Head
	outbox, registry, dispatcher common.Address
}

func (w Wallet) pin(ctx context.Context, chain uint8) (walletView, error) {
	var v walletView
	if w.Network == nil || chain > bridge.MetisToEthereum {
		return v, errors.New("missing approved bridge or unknown chain")
	}
	profile, ok := w.Network.BridgeProfile()
	if !ok {
		return v, errors.New("missing approved bridge")
	}
	v.profile = profile
	targets := []genesis.BridgeDeployment{profile.Hub, profile.Registry, profile.Receiver, profile.Escrow}
	v.client = w.Ethereum
	_, v.domain, _, _ = w.Network.HubProfile()
	if chain == bridge.MetisToEthereum {
		v.client = w.Metis
		v.domain, _, _ = w.Network.OutboxProfile()
		a := genesis.SystemAddresses()
		hashes := w.Network.CodeHashes()
		targets = nil
		for _, address := range []common.Address{a.L2Outbox, a.L2AssetMappingRegistry, a.L2BridgeDispatcher, a.L1Origin} {
			targets = append(targets, genesis.BridgeDeployment{Account: address, CodeHash: hashes[address]})
		}
	}
	if err := v.resolveBlock(ctx); err != nil {
		return v, err
	}
	for _, target := range targets {
		code, err := v.client.CodeAtHash(ctx, target.Account, v.block.Hash())
		if err != nil {
			return v, err
		}
		if len(code) == 0 || crypto.Keccak256Hash(code) != target.CodeHash {
			return v, errors.New("unapproved bridge deployment")
		}
	}
	v.outbox, v.registry, v.dispatcher = targets[0].Account, targets[1].Account, targets[2].Account
	forward, err := v.domain.Hash()
	if err != nil {
		return v, err
	}
	_, remote, _, _ := w.Network.HubProfile()
	if v.head == nil {
		remote, _, _ = w.Network.OutboxProfile()
	}
	reverse, err := remote.Hash()
	if err != nil {
		return v, err
	}
	domainCall := abimethod.Selector("sourceDomain()")
	for _, endpoint := range []struct {
		address  common.Address
		expected common.Hash
	}{{v.outbox, forward}, {v.dispatcher, reverse}} {
		raw, err := v.read(ctx, endpoint.address, domainCall[:])
		if err != nil {
			return v, err
		}
		if !bytes.Equal(raw, endpoint.expected[:]) {
			return v, errors.New("unexpected bridge instance")
		}
	}
	return v, nil
}

func (v walletView) read(ctx context.Context, to common.Address, data []byte) ([]byte, error) {
	return v.client.CallContractAtHash(ctx, ethereum.CallMsg{To: &to, Data: data}, v.block.Hash())
}

func (v walletView) finish(ctx context.Context, payer, to common.Address, value *big.Int, data []byte, terms Terms) (ActionPlan, error) {
	var plan ActionPlan
	if err := terms.validate(payer); err != nil {
		return plan, err
	}
	block := v.block.Hash()
	nonce, err := v.client.NonceAtHash(ctx, payer, block)
	if err != nil {
		return plan, err
	}
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: v.domain.SourceChainId, Nonce: nonce, Gas: terms.Gas, GasFeeCap: terms.MaxFeePerGas, GasTipCap: terms.MaxPriorityFeePerGas, To: &to, Value: value, Data: data})
	budget := new(big.Int).Mul(new(big.Int).SetUint64(terms.Gas), terms.MaxFeePerGas)
	required := tx.Cost()
	var da *big.Int
	if v.head != nil {
		raw, err := tx.MarshalBinary()
		if err != nil {
			return plan, err
		}
		var estimate metisrpc.FeeEstimate
		if err := v.client.Client().CallContext(ctx, &estimate, "metis_estimateTransactionFees", payer, hexutil.Bytes(raw)); err != nil {
			return plan, err
		}
		units, err := execution.MeterDA(tx, protocol.V1Rules().DAEnvelopeUnits)
		if err != nil {
			return plan, err
		}
		da, err = bridgeview.EstimatedDA(*v.head, protocol.ProtocolV1, tx, units, estimate)
		if err != nil {
			return plan, err
		}
		required.Add(required, da)
	}
	balance, err := v.client.BalanceAtHash(ctx, payer, block)
	if err != nil {
		return plan, err
	}
	if balance.Cmp(required) < 0 {
		return plan, errors.New("insufficient balance for principal, service fee and network budget")
	}
	result, err := v.client.CallContractAtHash(ctx, ethereum.CallMsg{From: payer, To: &to, Gas: tx.Gas(), GasFeeCap: tx.GasFeeCap(), GasTipCap: tx.GasTipCap(), Value: value, Data: data}, block)
	if err != nil {
		return plan, err
	}
	if to != v.outbox && to != v.dispatcher {
		if len(result) != 0 && !bytes.Equal(result, common.LeftPadBytes([]byte{1}, 32)) {
			return plan, errors.New("token declined approval")
		}
		plan.Approval = true
	} else if to == v.outbox {
		if len(result) != 32 {
			return plan, errors.New("missing simulated message ID")
		}
		plan.MessageIDs = []common.Hash{common.Hash(result)}
	}
	canonical, err := v.client.HeaderByNumber(ctx, v.block.Number)
	if err != nil {
		return ActionPlan{}, err
	}
	if canonical.Hash() != block {
		return ActionPlan{}, errors.New("wallet block replaced")
	}
	plan.Payer, plan.Block, plan.Transaction = payer, block, tx
	plan.ExecutionBudget, plan.DAFee = budget, da
	return plan, nil
}

func (w Wallet) PrepareGenericSend(ctx context.Context, direction uint8, payer common.Address, call bridge.GenericCall, terms Terms) (ActionPlan, error) {
	data, err := call.QuoteCall()
	if err != nil {
		return ActionPlan{}, err
	}
	v, err := w.pin(ctx, direction)
	if err != nil {
		return ActionPlan{}, err
	}
	q, err := v.quote(ctx, data, false)
	if err != nil {
		return ActionPlan{}, err
	}
	data, err = call.Send(q)
	if err != nil {
		return ActionPlan{}, err
	}
	envelope, err := call.Envelope(payer)
	if err != nil {
		return ActionPlan{}, err
	}
	return v.send(ctx, payer, envelope, q, data, terms)
}

func (v walletView) quote(ctx context.Context, data []byte, asset bool) (bridge.Quote, error) {
	raw, err := v.read(ctx, v.outbox, data)
	if err != nil {
		return bridge.Quote{}, err
	}
	q, err := bridge.DecodeQuote(raw, v.domain, asset)
	if err != nil {
		return bridge.Quote{}, err
	}
	if !q.Enabled || q.Paused {
		return bridge.Quote{}, errors.New("sending unavailable")
	}
	return q, nil
}

// PrepareAssetSend returns only the next payable action. When allowance is
// insufficient, the caller must prepare again after the approval is mined.
func (w Wallet) PrepareAssetSend(ctx context.Context, direction uint8, payer common.Address, asset bridge.AssetTransfer, terms Terms) (ActionPlan, error) {
	v, err := w.pin(ctx, direction)
	if err != nil {
		return ActionPlan{}, err
	}
	return v.prepareAsset(ctx, payer, asset, terms)
}

func (v walletView) prepareAsset(ctx context.Context, payer common.Address, asset bridge.AssetTransfer, terms Terms) (ActionPlan, error) {
	if err := terms.validate(payer); err != nil {
		return ActionPlan{}, err
	}
	direction := v.domain.Direction
	data, err := asset.QuoteCall()
	if err != nil {
		return ActionPlan{}, err
	}

	q, err := v.quote(ctx, data, true)
	if err != nil {
		return ActionPlan{}, err
	}
	for _, binding := range []struct {
		method   string
		expected common.Address
	}{{"registry()", v.registry}, {"escrow()", v.profile.Escrow.Account}} {
		getter := abimethod.Selector(binding.method)
		actual, err := v.read(ctx, v.outbox, getter[:])
		if err != nil {
			return ActionPlan{}, err
		}
		if !bytes.Equal(actual, common.LeftPadBytes(binding.expected[:], 32)) {
			return ActionPlan{}, errors.New("source route differs from approved deployment")
		}
	}
	raw, err := v.read(ctx, v.registry, bridge.RouteCall(asset.MappingCommitment))
	if err != nil {
		return ActionPlan{}, err
	}
	route, err := bridge.DecodeRoute(raw, direction)
	if err != nil {
		return ActionPlan{}, err
	}
	if err := q.ValidateAsset(asset, route, direction, v.profile.Escrow.Account, v.outbox); err != nil {
		return ActionPlan{}, err
	}
	if q.ApprovalToken != (common.Address{}) {
		allowance, err := v.read(ctx, q.ApprovalToken, bridge.AllowanceCall(payer, q.Spender))
		if err != nil {
			return ActionPlan{}, err
		}
		if len(allowance) != 32 {
			return ActionPlan{}, errors.New("invalid token allowance")
		}
		if new(big.Int).SetBytes(allowance).Cmp(asset.Amount) < 0 {
			approval, err := bridge.ApproveCall(q.Spender, asset.Amount)
			if err != nil {
				return ActionPlan{}, err
			}
			plan, err := v.finish(ctx, payer, q.ApprovalToken, new(big.Int), approval, terms)
			if err != nil {
				return ActionPlan{}, err
			}
			plan.Quote = &q
			return plan, nil
		}
	}
	data, err = asset.Send(q)
	if err != nil {
		return ActionPlan{}, err
	}
	envelope, err := asset.Envelope(payer)
	if err != nil {
		return ActionPlan{}, err
	}
	return v.send(ctx, payer, envelope, q, data, terms)
}

// The simulated ID is provisional. A competing append can change the nonce
// before inclusion. Resolve the final ID from the canonical source receipt.
func (v walletView) send(ctx context.Context, payer common.Address, env bridge.Envelope, q bridge.Quote, data []byte, terms Terms) (ActionPlan, error) {
	selector := abimethod.Selector("checkpoint()")
	raw, err := v.read(ctx, v.outbox, selector[:])
	if err != nil {
		return ActionPlan{}, err
	}
	if len(raw) != 96 || !new(big.Int).SetBytes(raw[32:64]).IsUint64() || !new(big.Int).SetBytes(raw[64:96]).IsUint64() || binary.BigEndian.Uint64(raw[88:]) != v.profile.EpochCapacity {
		return ActionPlan{}, errors.New("unexpected source checkpoint")
	}
	nonce := binary.BigEndian.Uint64(raw[56:64])
	id := env.Commitments(q.SourceDomain, nonce).MessageID
	plan, err := v.finish(ctx, payer, v.outbox, q.RequiredValue, data, terms)
	if err != nil {
		return ActionPlan{}, err
	}
	if len(plan.MessageIDs) != 1 || id != plan.MessageIDs[0] {
		return ActionPlan{}, errors.New("simulated message differs from selected sender, position or payload")
	}
	plan.Quote = &q
	return plan, nil
}

func (v *walletView) resolveBlock(ctx context.Context) error {
	if v.client == nil {
		return errors.New("missing chain client")
	}
	id, err := v.client.ChainID(ctx)
	if err != nil {
		return err
	}
	if id.Cmp(v.domain.SourceChainId) != 0 {
		return errors.New("unexpected chain ID")
	}
	if v.domain.Direction == bridge.MetisToEthereum {
		if err := v.client.Client().CallContext(ctx, &v.head, "metis_getCommonHead"); err != nil {
			return err
		}
		if v.head == nil {
			return errors.New("missing Metis CommonHead")
		}
		v.block, err = v.client.HeaderByHash(ctx, v.head.ExecutionHash)
		if err == nil && (v.block.Hash() != v.head.ExecutionHash || v.block.Root != v.head.ExecutionRoot || v.block.Number.Uint64() != v.head.E) {
			return errors.New("inconsistent Metis CommonHead")
		}
	} else {
		g, err := v.client.HeaderByNumber(ctx, new(big.Int))
		if err != nil {
			return err
		}
		if g.Hash() != v.domain.SourceNetworkInstanceId {
			return errors.New("wrong Ethereum genesis")
		}
		v.block, err = v.client.HeaderByNumber(ctx, nil)
		if err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}

	return nil
}
