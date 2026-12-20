package chainview

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	nativeState "github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

var (
	bridgeFeeCollected    = crypto.Keccak256Hash([]byte("BridgeFeeCollected(bytes32,uint256)"))
	treasuryWithdrawal    = crypto.Keccak256Hash([]byte("Withdrawal(address,uint256)"))
	operationsWithdrawal  = crypto.Keccak256Hash([]byte("Withdrawal(address,address,uint256)"))
	rewardDeposit         = crypto.Keccak256Hash([]byte("RewardPoolDeposit(uint64,uint64)"))
	keyRevealFeeSubmitted = crypto.Keccak256Hash([]byte("KeyRevealFeeSubmitted(uint64,address,address,uint256,uint256)"))
)

// VaultFlows opens the installed index, rebuilding older entries from authenticated history.
func (n *View) VaultFlows(h *types.Header) (*execution.VaultFlows, error) {
	if h.Number.Uint64() > n.head.E {
		return nil, errors.New("unpublished execution block")
	}
	key := storage.VaultFlowKey(h.Hash())
	has, err := n.cl.Has(key)
	if err != nil {
		return nil, err
	}
	if has {
		raw, err := n.cl.Get(key)
		if err != nil {
			return nil, err
		}
		var flows execution.VaultFlows
		if err = rlp.DecodeBytes(raw, &flows); err != nil {
			return nil, err
		}
		return &flows, nil
	}
	if h.Number.Uint64() == n.image.Execution.Number {
		return n.genesisFlows(h)
	}
	_, native, err := n.NativeStateAt(*h.SlotNumber - 1)
	if err != nil {
		return nil, err
	}
	receipts, txs, err := n.ExecutionChain().BlockReceipts(h)
	if err != nil {
		return nil, err
	}
	block := n.ExecutionChain().GetBlock(h.Hash(), h.Number.Uint64())
	if block == nil {
		return nil, errors.New("missing vault index block")
	}
	var daPrice uint64
	if len(txs) > 0 {
		daPrice, err = storage.NewExecution(n.el, n.cl).BlockDAPrice(h.Hash())
		if err != nil {
			return nil, err
		}
	}
	prior := n.GetHeader(h.ParentHash, h.Number.Uint64()-1)
	if prior == nil {
		return nil, errors.New("missing vault index parent")
	}
	before, err := n.StateAt(prior.Root, prior.Number, prior.Time)
	if err != nil {
		return nil, err
	}
	after, err := n.StateAt(h.Root, h.Number, h.Time)
	if err != nil {
		return nil, err
	}
	requests, err := n.ExecutionRequests(h.Hash())
	if err != nil {
		return nil, err
	}
	if h.RequestsHash == nil || types.CalcRequestsHash(requests) != *h.RequestsHash {
		return nil, errors.New("vault index execution requests differ from the authenticated header")
	}
	record, err := n.InstalledReplay(*h.SlotNumber)
	if err != nil {
		return nil, err
	}
	bid := record.Winner.Bid
	if record.Header.Kind != uint8(protocol.Normal) || record.Header.ExecutionHash != h.Hash() || record.Validator != nil && h.Coinbase != common.Address(native.Validator) || record.Validator == nil && (bid.ExecutionHash != h.Hash() || common.Address(native.Members[bid.SequencerIndex].Beneficiary) != h.Coinbase) {
		return nil, errors.New("vault history differs from installed NORMAL")
	}
	rewards := nativeState.Rewards{Coinbase: h.Coinbase, ValidatorBeneficiary: common.Address(native.Validator), BidGwei: bid.Amount}
	if record.Validator == nil && native.Custody.RewardPoolGwei >= native.FixedReward {
		rewards.PaidFixedRewardGwei = native.FixedReward
	}
	return ComputeVaultFlows(n.image, before, after, block, receipts, daPrice, native.Custody.PendingPenaltyGwei, rewards, requests)
}

func (n *View) genesisFlows(h *types.Header) (*execution.VaultFlows, error) {
	db, err := n.ExecutionChain().StateAt(h.Root, h.Number, h.Time)
	if err != nil {
		return nil, err
	}
	treasury, vault := genesis.FeeVaultAddresses()
	var flows execution.VaultFlows
	for addr, f := range map[common.Address]*execution.VaultFlow{treasury: &flows.Treasury, vault: &flows.OperationsVault} {
		f.Closing.Set(db.GetBalance(addr).ToBig())
		f.Opening.Set(&f.Closing)
	}
	return &flows, db.Error()
}

// ComputeVaultFlows reconciles the block's receipts and withdrawals against both state roots.
func ComputeVaultFlows(image *genesis.Image, before, after *state.StateDB, b *types.Block, receipts types.Receipts, price, penalty uint64, rewards nativeState.Rewards, requests [][]byte) (*execution.VaultFlows, error) {
	h := b.Header()
	var flows execution.VaultFlows
	treasury, vault := genesis.FeeVaultAddresses()
	byAddress := map[common.Address]*execution.VaultFlow{treasury: &flows.Treasury, vault: &flows.OperationsVault}
	gwei := big.NewInt(params.GWei)
	flows.Treasury.Penalties.Mul(new(big.Int).SetUint64(penalty), gwei)
	domain, _, enabled := image.OutboxProfile()
	if err := classifyVaultReceipts(domain, enabled, &flows, h, b.Transactions(), receipts, price, image.Schedule.RulesAt(h.Time).DAEnvelopeUnits); err != nil {
		return nil, err
	}
	if err := classifyKeyRevealTips(byAddress[h.Coinbase], after, requests); err != nil {
		return nil, err
	}
	for _, credit := range []struct {
		addr   common.Address
		amount uint64
	}{{rewards.Coinbase, rewards.PaidFixedRewardGwei}, {rewards.ValidatorBeneficiary, rewards.BidGwei}} {
		if f := byAddress[credit.addr]; f != nil {
			f.RolePayments.Add(&f.RolePayments, new(big.Int).Mul(new(big.Int).SetUint64(credit.amount), gwei))
		}
	}
	for _, w := range b.Withdrawals() {
		if f := byAddress[w.Address]; f != nil {
			f.RolePayments.Add(&f.RolePayments, new(big.Int).Mul(new(big.Int).SetUint64(w.Amount), gwei))
		}
	}
	for addr, f := range byAddress {
		f.Opening.Set(before.GetBalance(addr).ToBig())
		f.Closing.Set(after.GetBalance(addr).ToBig())
		f.ExternalIn.Sub(&f.Closing, &f.Opening)
		for _, out := range []*big.Int{&f.Withdrawals, &f.RewardDeposits} {
			f.ExternalIn.Add(&f.ExternalIn, out)
		}
		for _, in := range []*big.Int{&f.Fees, &f.DAFeeWei, &f.BridgeFees, &f.Tips, &f.Penalties, &f.RolePayments, &f.KeyRevealFees, &f.KeyRevealTips} {
			f.ExternalIn.Sub(&f.ExternalIn, in)
		}
		if f.ExternalIn.Sign() < 0 {
			return nil, errors.New("unreconciled vault outflow")
		}
	}
	return &flows, errors.Join(before.Error(), after.Error())
}

func classifyKeyRevealTips(coinbase *execution.VaultFlow, after *state.StateDB, requests [][]byte) error {
	escrow := genesis.DepositEscrowAddress()
	for _, family := range requests {
		if len(family) == 0 || family[0] != protocol.KeyRevealRequestType {
			continue
		}
		var reveals []protocol.KeyRevealCommitment
		if err := protocol.UnmarshalSSZ(&reveals, family[1:]); err != nil {
			return err
		}
		for _, reveal := range reveals {
			fee, err := execution.ReadKeyRevealFee(after, escrow, reveal.Sequence)
			if err != nil {
				return err
			}
			if fee.Status != execution.KeyRevealFeeSettled {
				return errors.New("revealed request lacks settled key reveal tip")
			}
			if coinbase != nil {
				coinbase.KeyRevealTips.Add(&coinbase.KeyRevealTips, fee.TipWei.ToBig())
			}
		}
	}
	return nil
}

func classifyVaultReceipts(domain bridge.SourceDomain, enabled bool, flows *execution.VaultFlows, h *types.Header, txs types.Transactions, receipts types.Receipts, price uint64, envelopeUnits uint32) error {
	treasury, vault := genesis.FeeVaultAddresses()
	byAddress := map[common.Address]*execution.VaultFlow{treasury: &flows.Treasury, vault: &flows.OperationsVault}
	var priorGas uint64
	for i, tx := range txs {
		r := receipts[i]
		gas := new(big.Int).SetUint64(r.CumulativeGasUsed - priorGas)
		priorGas = r.CumulativeGasUsed
		flows.Treasury.Fees.Add(&flows.Treasury.Fees, new(big.Int).Mul(gas, h.BaseFee))
		if f := byAddress[h.Coinbase]; f != nil {
			tip, err := tx.EffectiveGasTip(h.BaseFee)
			if err != nil {
				return err
			}
			f.Tips.Add(&f.Tips, new(big.Int).Mul(gas, tip))
		}
		units, err := execution.MeterDA(tx, envelopeUnits)
		if err != nil {
			return err
		}
		flows.OperationsVault.DAFeeWei.Add(&flows.OperationsVault.DAFeeWei, execution.DAFee(units, price))
		if r.Status != types.ReceiptStatusSuccessful {
			continue
		}
		if err := classifyVaultLogs(domain, enabled, flows, r.Logs); err != nil {
			return err
		}
	}
	return nil
}

func classifyVaultLogs(domain bridge.SourceDomain, enabled bool, flows *execution.VaultFlows, logs []*types.Log) error {
	treasury, vault := genesis.FeeVaultAddresses()
	// _collectFee precedes each append. An EpochSealed log can intervene.
	var pending *types.Log
	for _, l := range logs {
		if len(l.Topics) == 0 {
			continue
		}
		switch {
		case l.Address == genesis.OutboxAddress() && l.Topics[0] == bridgeFeeCollected:
			if !enabled || pending != nil || len(l.Topics) != 2 || len(l.Data) != 32 {
				return errors.New("invalid bridge fee collection")
			}
			pending = l
		case l.Address == genesis.OutboxAddress() && l.Topics[0] == bridge.MessageAppendedID:
			amount, err := matchedBridgeFee(domain, pending, l)
			if err != nil {
				return err
			}
			flows.OperationsVault.BridgeFees.Add(&flows.OperationsVault.BridgeFees, amount)
			pending = nil
		case l.Address == genesis.RequestHubAddress() && l.Topics[0] == keyRevealFeeSubmitted:
			if len(l.Topics) != 4 || len(l.Data) != 64 {
				return errors.New("invalid key reveal fee submission log")
			}
			flows.OperationsVault.KeyRevealFees.Add(&flows.OperationsVault.KeyRevealFees, new(big.Int).SetBytes(l.Data[:32]))
		case l.Address == treasury && l.Topics[0] == treasuryWithdrawal:
			if err := recordWithdrawal(&flows.Treasury, l, 2); err != nil {
				return err
			}
		case l.Address == vault && l.Topics[0] == operationsWithdrawal:
			if err := recordWithdrawal(&flows.OperationsVault, l, 3); err != nil {
				return err
			}
		case l.Address == treasury && l.Topics[0] == rewardDeposit:
			amount := new(big.Int).SetBytes(l.Data)
			flows.Treasury.RewardDeposits.Add(&flows.Treasury.RewardDeposits, amount.Mul(amount, big.NewInt(params.GWei)))
		}
	}
	if pending != nil {
		return errors.New("bridge fee without append")
	}
	return nil
}

func matchedBridgeFee(domain bridge.SourceDomain, payment, appended *types.Log) (*big.Int, error) {
	if payment == nil {
		return nil, errors.New("missing matching bridge fee")
	}
	env, ids, _, err := bridge.DecodeAppendLog(domain, appended.Topics, appended.Data)
	if err != nil {
		return nil, err
	}
	if ids.MessageID != payment.Topics[1] || env.SourceFee.AmountWei.Cmp(new(big.Int).SetBytes(payment.Data)) != 0 {
		return nil, errors.New("bridge fee differs from appended envelope")
	}
	return env.SourceFee.AmountWei, nil
}

func recordWithdrawal(flow *execution.VaultFlow, log *types.Log, topics int) error {
	if len(log.Data) != common.HashLength || len(log.Topics) != topics {
		return errors.New("invalid vault withdrawal")
	}
	flow.Withdrawals.Add(&flow.Withdrawals, new(big.Int).SetBytes(log.Data))
	return nil
}
