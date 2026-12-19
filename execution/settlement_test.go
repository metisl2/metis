package execution

import (
	"encoding/json"
	"math"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/protocol"
	native "github.com/metisl2/metis/state"
)

func TestHubStorageLayout(t *testing.T) {
	raw, err := os.ReadFile("../spec/state/key-reveal.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Fee struct {
			HubLayoutID common.Hash
			Storage     map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Fee.HubLayoutID != HubLayoutID {
		t.Fatal("Hub layout identity differs from the KeyReveal specification")
	}
	for field, slot := range map[string]int{
		"hubOwner":              HubOwnerSlot,
		"hubPendingOwner":       HubPendingOwnerSlot,
		"hubInstance":           HubInstanceSlot,
		"hubCursors":            HubCursorSlot,
		"hubQueue":              HubQueueSlot,
		"hubLayoutID":           HubLayoutSlot,
		"hubCreationAuthorized": HubCreationAuthorizedSlot,
		"hubKeyRevealDAFee":     HubKeyRevealDAFeeSlot,
		"hubSequencers":         HubSequencerSlot,
		"hubPendingOwners":      HubNominationSlot,
	} {
		var expected int
		if err := json.Unmarshal(spec.Fee.Storage[field], &expected); err != nil || expected != slot {
			t.Errorf("%s: slot %d, specification %s (%v)", field, slot, spec.Fee.Storage[field], err)
		}
	}
}

func settlementContext(t *testing.T) (*Candidate, *vm.EVM) {
	t.Helper()
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	config.BogotaTime = nil
	block := vm.BlockContext{BlockNumber: big.NewInt(1), Time: 1, SlotNum: 1, CanTransfer: core.CanTransfer, Transfer: core.Transfer, Random: new(common.Hash), CostPerStateByte: params.CostPerStateByte}
	evm := vm.NewEVM(block, db, &config, vm.Config{})
	t.Cleanup(evm.Release)
	return &Candidate{State: db, Header: &types.Header{Coinbase: common.Address{0: 1}}, Accesses: bal.NewConstructionBlockAccessList()}, evm
}

func installSettlementRuntime(t *testing.T, db *state.StateDB, addr common.Address, name string) {
	t.Helper()
	raw, err := os.ReadFile("../contracts/out/" + name + ".sol/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var compiled struct {
		DeployedBytecode struct{ Object hexutil.Bytes }
	}
	if err := json.Unmarshal(raw, &compiled); err != nil {
		t.Fatal(err)
	}
	db.SetCode(addr, compiled.DeployedBytecode.Object, tracing.CodeChangeGenesis)
}

func TestIdentityUpdateLimit(t *testing.T) {
	hub := protocol.RequestHubAddress()
	c, evm := settlementContext(t)
	installSettlementRuntime(t, c.State, hub, "L2RequestHub")
	var updates []native.IdentityUpdate
	for i := range uint64(80) {
		u := native.IdentityUpdate{Index: i, Owner: common.Address{19: byte(i + 1)}, Exiting: i < 16}
		if i < 64 {
			for slot, word := range HubIdentitySlots(u) {
				c.State.SetState(hub, slot, word)
			}
		}
		switch {
		case i < 16:
			u = native.IdentityUpdate{Index: i}
		case i < 32:
			u.Nominee = common.Address{19: byte(i + 2)}
			u.Nomination = i + 1
		case i < 64:
			continue
		}
		updates = append(updates, u)
	}
	c.State.Finalise(evm.GetRules())
	for _, count := range []int{1, 16, 17, 32, 33, 47} {
		partial := &Candidate{State: c.State.Copy(), Header: c.Header, Accesses: bal.NewConstructionBlockAccessList()}
		machine := vm.NewEVM(evm.Context, partial.State, evm.ChainConfig(), vm.Config{})
		err := partial.syncSequencers(machine, hub, updates[:count], 17, partial.systemCall)
		machine.Release()
		if err != nil {
			t.Fatalf("%d-item sync: %v", count, err)
		}
		for i, update := range updates {
			want := update
			if i >= count {
				var err error
				want, _, err = ReadHubIdentity(c.State, hub, update.Index)
				if err != nil {
					t.Fatal(err)
				}
			}
			if got, _, err := ReadHubIdentity(partial.State, hub, update.Index); err != nil || got != want {
				t.Fatal("incorrect identity prefix", count, update.Index, got, want, err)
			}
		}
	}
	var calls int
	var gas vm.GasBudget
	capture := func(evm *vm.EVM, to common.Address, data []byte, post uint32) ([]byte, vm.GasBudget, error) {
		calls++
		if len(data) != 7748 || hexutil.Encode(data[:4]) != "0x96f38f05" || post != 17 || to != hub {
			t.Fatal("wrong identity call")
		}
		output, remaining, err := c.systemCall(evm, to, data, post)
		gas = remaining
		return output, remaining, err
	}
	if err := c.syncSequencers(evm, hub, nil, 17, capture); err != nil || calls != 0 {
		t.Fatal("empty batch issued a system call")
	}
	if err := c.syncSequencers(evm, hub, append(updates, native.IdentityUpdate{Index: 80}), 17, capture); err == nil || calls != 0 {
		t.Fatal("oversized batch dispatched")
	}
	if err := c.syncSequencers(evm, hub, updates, 17, capture); err != nil || calls != 1 {
		t.Fatalf("48-item sync: %v, calls %d", err, calls)
	}
	t.Logf("execution used=%d remaining=%d, state used=%d remaining=%d spill=%d", gas.UsedExecutionGas, gas.ExecutionGas, gas.UsedStateGas, gas.StateGas, gas.Spilled)
	if gas.ExecutionGas == 0 || gas.UsedStateGas != 32*params.StorageCreationSize*params.CostPerStateByte {
		t.Fatal("expected 16 new owners and 16 new nominations")
	}
}

func TestEndBlockRewards(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fixed, bid uint64
		alias      bool
	}{
		{"both", 3, 7, false}, {"same address", math.MaxUint64, math.MaxUint64, true}, {"bid only", 0, 7, false}, {"fixed only", 3, 0, false}, {"zero", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, evm := settlementContext(t)
			a, b := c.Header.Coinbase, common.Address{0: 2}
			if tc.alias {
				b = a
			}
			delta := new(big.Int)
			rewards := native.Rewards{Coinbase: a, ValidatorBeneficiary: b, PaidFixedRewardGwei: tc.fixed, BidGwei: tc.bid}
			if err := c.payRewards(evm, rewards, 3, delta); err != nil {
				t.Fatal(err)
			}
			want := new(big.Int).Add(new(big.Int).SetUint64(tc.fixed), new(big.Int).SetUint64(tc.bid))
			want.Mul(want, big.NewInt(1_000_000_000))
			if delta.Cmp(want) != 0 || c.Rewards != rewards || len(c.Receipts) != 0 || len(c.State.Logs()) != 0 {
				t.Fatal("incorrect settlement accounting")
			}
			totals := map[common.Address]*big.Int{a: new(big.Int).SetUint64(tc.fixed)}
			if tc.alias {
				totals[a].Add(totals[a], new(big.Int).SetUint64(tc.bid))
			} else {
				totals[b] = new(big.Int).SetUint64(tc.bid)
			}
			for address, value := range totals {
				value.Mul(value, big.NewInt(1_000_000_000))
				if c.State.GetBalance(address).ToBig().Cmp(value) != 0 || c.State.GetNonce(address) != 0 {
					t.Fatal("wrong immediate credit")
				}
				account := c.Accesses.Accounts[address]
				if value.Sign() == 0 {
					if c.State.Exist(address) || account != nil {
						t.Fatal("zero payment touched recipient")
					}
				} else if account == nil || len(account.BalanceChanges) != 1 || account.BalanceChanges[3] == nil || account.BalanceChanges[3].ToBig().Cmp(value) != 0 {
					t.Fatal("post-transaction balance missing from BAL")
				}
			}
		})
	}
}

func TestMemberRefundEndBlock(t *testing.T) {
	for _, kind := range []protocol.RequestKind{protocol.TopUp, protocol.TopUpBid} {
		c, evm := settlementContext(t)
		hub, escrow := protocol.RequestHubAddress(), common.HexToAddress("0x4200000000000000000000000000000000001101")
		installSettlementRuntime(t, c.State, hub, "L2RequestHub")
		installSettlementRuntime(t, c.State, escrow, "L2DepositEscrow")
		owner := c.Header.Coinbase
		for slot, word := range HubIdentitySlots(native.IdentityUpdate{Index: 0, Owner: owner}) {
			c.State.SetState(hub, slot, word)
		}
		c.State.SetState(hub, common.Hash{31: HubLayoutSlot}, HubLayoutID)
		c.State.SetCode(owner, common.FromHex("0x5f5ffd"), tracing.CodeChangeGenesis)
		c.State.SetBalance(owner, uint256.NewInt(3_000_000_000), tracing.BalanceIncreaseGenesisBalance)
		c.State.Finalise(evm.GetRules())
		data := make([]byte, 36)
		copy(data, common.FromHex("0x699aeb77"))
		if kind == protocol.TopUpBid {
			copy(data, common.FromHex("0x422bd408"))
		}
		c.State.Prepare(evm.GetRules(), owner, owner, &hub, nil, nil)
		c.State.SetTxContext(common.Hash{}, 0, 1)
		evm.SetTxContext(vm.TxContext{Origin: owner, GasPrice: new(uint256.Int)})
		if _, _, err := evm.Call(owner, hub, data, vm.NewGasBudget(5_000_000, 0), uint256.NewInt(3_000_000_000)); err != nil {
			t.Fatal(err)
		}
		c.Accesses.Merge(c.State.Finalise(evm.GetRules()))
		queued, err := ReadQueuedRequest(c.State, hub, 1)
		if err != nil || queued.Kind != kind || queued.Applicant != owner || queued.Recipient != owner || queued.GweiAmount != 3 || queued.Entity != 0 {
			t.Fatal("queued deposit", err, queued)
		}
		if _, last, err := ReadHubIdentity(c.State, hub, 0); err != nil || last != 1 {
			t.Fatal("missing request slot")
		}
		frozen := NormalContext{Hub: hub, Escrow: escrow}
		frozen.HubCodeHash = c.State.GetCodeHash(hub)
		frozen.EscrowCodeHash = c.State.GetCodeHash(escrow)
		ledger := native.BidState{Members: map[uint64]native.Member{0: {Owner: native.Address(owner)}}}
		if err := AuditHub(c.State, frozen, &ledger, 1); err != nil {
			t.Fatal(err)
		}
		wrong := frozen
		wrong.HubCodeHash[0] ^= 1
		if err := AuditHub(c.State, wrong, &ledger, 1); err == nil {
			t.Fatal("accepted wrong Hub code hash")
		}
		for _, slot := range []common.Hash{{31: HubLayoutSlot}, mappingSlot(0, HubSequencerSlot), mappingSlot(1, HubQueueSlot)} {
			bad := c.State.Copy()
			bad.SetState(hub, slot, common.Hash{})
			if err := AuditHub(bad, frozen, &ledger, 1); err == nil {
				t.Fatalf("inconsistent Hub slot %s accepted", slot)
			}
		}
		bad := c.State.Copy()
		bad.SetState(escrow, common.Hash{31: escrowLiabilitySlot}, common.Hash{})
		if err := AuditHub(bad, frozen, &ledger, 1); err == nil {
			t.Fatal("inconsistent Escrow liability accepted")
		}
		frozen.Consume = func(requests []protocol.HubRequest) (native.EndBlockResolution, error) {
			if len(requests) != 1 || requests[0] != queued {
				t.Fatal("export differs from original request")
			}
			return native.EndBlockResolution{
				ConsumedSequence: 1, Rewards: native.Rewards{Coinbase: owner, PaidFixedRewardGwei: 2},
				Deposits:   []protocol.DepositResolution{{Request: queued, Accepted: false}},
				Identities: []native.IdentityUpdate{{Index: 0}},
			}, nil
		}
		delta := new(big.Int)
		if err := c.endBlock(evm, frozen, 2, delta, c.systemCall); err != nil {
			t.Fatal(err)
		}
		held, err := ReadDeposit(c.State, escrow, 1)
		if err != nil || held.Status != DepositRefunded || !c.State.GetBalance(escrow).IsZero() || c.State.GetBalance(owner).Uint64() != 5_000_000_000 || delta.Int64() != 2_000_000_000 {
			t.Fatal("member refund", held, err, delta)
		}
		if liability, err := ReadEscrowLiability(c.State, escrow); err != nil || !liability.IsZero() {
			t.Fatal("unsettled liability")
		}
		if err := c.resolveDeposit(evm, escrow, queued, false, 2, delta, c.systemCall); err == nil {
			t.Fatal("duplicate refund")
		}
	}
}
