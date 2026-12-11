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
	"github.com/metisl2/metis/storage"
)

var (
	treasuryWithdrawal = crypto.Keccak256Hash([]byte("Withdrawal(address,uint256)"))
	daWithdrawal       = crypto.Keccak256Hash([]byte("Withdrawal(address,address,uint256)"))
	rewardDeposit      = crypto.Keccak256Hash([]byte("RewardPoolDeposit(uint64,uint64)"))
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
	return ComputeVaultFlows(before, after, block, receipts, daPrice, native.Custody.PendingPenaltyGwei, n.image.FrozenExecution().Forks.Heights[execution.FinalHubRelease-1], requests)
}

func (n *View) genesisFlows(h *types.Header) (*execution.VaultFlows, error) {
	db, err := n.ExecutionChain().StateAt(h.Root, h.Number, h.Time)
	if err != nil {
		return nil, err
	}
	treasury, vault, _ := genesis.FeeVaultAddresses()
	var flows execution.VaultFlows
	for addr, f := range map[common.Address]*execution.VaultFlow{treasury: &flows.Treasury, vault: &flows.DAVault} {
		f.Closing.Set(db.GetBalance(addr).ToBig())
		f.Opening.Set(&f.Closing)
	}
	return &flows, db.Error()
}

// ComputeVaultFlows reconciles the block's receipts and withdrawals against both state roots.
func ComputeVaultFlows(before, after *state.StateDB, b *types.Block, receipts types.Receipts, price, penalty, hubSchemaFrom uint64, requests [][]byte) (*execution.VaultFlows, error) {
	h := b.Header()
	var flows execution.VaultFlows
	treasury, vault, _ := genesis.FeeVaultAddresses()
	byAddress := map[common.Address]*execution.VaultFlow{treasury: &flows.Treasury, vault: &flows.DAVault}
	gwei := big.NewInt(params.GWei)
	flows.Treasury.Penalties.Mul(new(big.Int).SetUint64(penalty), gwei)
	if err := classifyVaultReceipts(&flows, h, b.Transactions(), receipts, price); err != nil {
		return nil, err
	}
	if err := classifyKeyRevealVaultFlows(&flows.DAVault, byAddress[h.Coinbase], after, hubSchemaFrom, requests); err != nil {
		return nil, err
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
		for _, in := range []*big.Int{&f.Fees, &f.Tips, &f.Penalties, &f.RolePayments, &f.KeyRevealFees, &f.KeyRevealTips} {
			f.ExternalIn.Sub(&f.ExternalIn, in)
		}
		if f.ExternalIn.Sign() < 0 {
			return nil, errors.New("unreconciled vault outflow")
		}
	}
	return &flows, errors.Join(before.Error(), after.Error())
}

func classifyKeyRevealVaultFlows(daVault, coinbase *execution.VaultFlow, after *state.StateDB, hubSchemaFrom uint64, requests [][]byte) error {
	escrow := genesis.DepositEscrowAddress()
	for _, family := range requests {
		if len(family) == 0 {
			continue
		}
		switch family[0] {
		case protocol.HubRequestType:
			if err := collectAdmissionFees(daVault, after, escrow, family[1:], hubSchemaFrom); err != nil {
				return err
			}
		case protocol.KeyRevealRequestType:
			var reveals []protocol.KeyRevealCommitment
			if err := protocol.UnmarshalSSZ(&reveals, family[1:]); err != nil {
				return err
			}
			for _, reveal := range reveals {
				fee, err := execution.ReadKeyRevealFee(after, escrow, reveal.Sequence)
				if err != nil {
					return err
				}
				if fee.Status != execution.KeyRevealFeeSettled || !fee.DAFeePaid {
					return errors.New("revealed request lacks settled key reveal fee")
				}
				if coinbase != nil {
					coinbase.KeyRevealTips.Add(&coinbase.KeyRevealTips, fee.TipWei.ToBig())
				}
			}
		}
	}
	return nil
}

func collectAdmissionFees(vault *execution.VaultFlow, after *state.StateDB, escrow common.Address, encoded []byte, hubSchemaFrom uint64) error {
	prefix, err := protocol.DecodeRequestPrefix(encoded, hubSchemaFrom)
	if err != nil {
		return err
	}
	for _, request := range prefix {
		if !request.KeyRequest() {
			continue
		}
		fee, err := execution.ReadKeyRevealFee(after, escrow, request.Sequence)
		if err != nil {
			return err
		}
		if fee.Status == execution.KeyRevealFeeMissing || fee.Status == execution.KeyRevealFeePendingAdmission {
			return errors.New("exported key request has unresolved admission fee")
		}
		// The sequence entered CL in this block. Its fee stays paid
		// when a later item in this prefix cancels it after admission.
		if fee.DAFeePaid {
			vault.KeyRevealFees.Add(&vault.KeyRevealFees, fee.DAFeeWei.ToBig())
		}
	}
	return nil
}

func classifyVaultReceipts(flows *execution.VaultFlows, h *types.Header, txs types.Transactions, receipts types.Receipts, price uint64) error {
	treasury, vault, _ := genesis.FeeVaultAddresses()
	byAddress := map[common.Address]*execution.VaultFlow{treasury: &flows.Treasury, vault: &flows.DAVault}
	gwei := big.NewInt(params.GWei)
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
		units, err := execution.MeterDA(tx)
		if err != nil {
			return err
		}
		flows.DAVault.Fees.Add(&flows.DAVault.Fees, execution.DAFee(units, price))
		for _, l := range r.Logs {
			f := byAddress[l.Address]
			if f == nil || len(l.Topics) == 0 {
				continue
			}
			amount := new(big.Int).SetBytes(l.Data)
			switch {
			case l.Address == treasury && l.Topics[0] == treasuryWithdrawal, l.Address == vault && l.Topics[0] == daWithdrawal:
				f.Withdrawals.Add(&f.Withdrawals, amount)
			case l.Address == treasury && l.Topics[0] == rewardDeposit:
				f.RewardDeposits.Add(&f.RewardDeposits, amount.Mul(amount, gwei))
			}
		}
	}
	return nil
}
