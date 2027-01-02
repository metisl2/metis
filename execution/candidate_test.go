package execution_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	cl "github.com/metisl2/metis/state"
)

func TestExecutionForkAcrossConsensusOnlyResults(t *testing.T) {
	// No NORMAL occurred between these two activations. V2 changes the
	// geth fork, V3 retains it. Both must be checked from the last EL time.
	rules := protocol.V1Rules()
	rules.ExecutionFork = forks.Bogota
	schedule, err := protocol.NewSchedule(1, 990, []protocol.ProtocolUpgrade{
		{Timestamp: 1000, Version: 2}, {Timestamp: 1100, Version: 3},
	}, protocol.RuleTransition{From: 1, To: 2, Rules: rules}, protocol.RuleTransition{From: 2, To: 3, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	config.BogotaTime = new(uint64(1000))
	parent := &types.Header{Time: 990}
	release := execution.Release{Schedule: schedule}
	if _, err := release.ExecutionUpgrades(&config, parent, 1105); err != nil {
		t.Fatal(err)
	}
	// The parent and target agree even with this late activation. Checking
	// only those endpoints would miss the wrong V2 execution environment.
	config.BogotaTime = new(uint64(1100))
	_, err = release.ExecutionUpgrades(&config, parent, 1105)
	if config.LatestFork(parent.Time) != forks.Amsterdam || config.LatestFork(1105) != forks.Bogota || err == nil {
		t.Fatal("failed to distinguish a skipped intermediate fork")
	}
}

type senderReader struct {
	state.Reader
	address  common.Address
	cause    error
	codeHash common.Hash
}

func (r senderReader) Account(address common.Address) (*types.StateAccount, error) {
	if address != r.address {
		return r.Reader.Account(address)
	}
	if r.cause != nil {
		return nil, r.cause
	}
	account := types.NewEmptyStateAccount()
	account.Balance.SetUint64(200000)
	account.CodeHash = r.codeHash[:]
	return account, nil
}

func TestCandidateTransactions(t *testing.T) {
	img := testgenesis.Approved(t)
	bc := candidateChain(t, img)
	parent := bc.CurrentHeader()
	db, err := bc.StateAt(parent.Root, parent.Number, parent.Time)
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	addr := crypto.CreateAddress(sender, 1)
	coinbase := common.HexToAddress("0x1234")

	parentID := img.Commitments.GenesisBlockID
	native, err := img.BidState()
	if err != nil {
		t.Fatal(err)
	}
	h, err := execution.NormalHeader(bc.Config(), parent, 7, parentID, parent.Time+1, coinbase, native.Execution)
	if err != nil {
		t.Fatal(err)
	}
	block := core.NewEVMBlockContext(h, bc, &h.Coinbase)
	if block.Random == nil || *block.Random != (common.Hash{}) || !bc.Config().Rules(h.Number, block.Random != nil, h.Time).IsMerge {
		t.Fatal("expected post-Merge zero PREVRANDAO")
	}
	if *h.ParentBeaconRoot != parentID || h.ParentHash != img.Commitments.ExecutionBlockHash {
		t.Fatal("parent identities")
	}
	// On empty input, record the environment. Otherwise revert.
	runtime := []byte{byte(vm.CALLDATASIZE), byte(vm.ISZERO), byte(vm.PUSH1), 8, byte(vm.JUMPI), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT), byte(vm.JUMPDEST)}
	for slot, op := range []vm.OpCode{vm.NUMBER, vm.SLOTNUM, vm.TIMESTAMP, vm.PREVRANDAO, vm.COINBASE} {
		runtime = append(runtime, byte(op), byte(vm.PUSH1), byte(slot), byte(vm.SSTORE))
	}
	frozen := img.FrozenExecution()
	if _, err := execution.ExecuteNormal(t.Context(), bc, parent, execution.ReplayFrom(func(common.Hash) (*state.StateDB, error) { return db, nil }), h, nil, frozen); !errors.Is(err, execution.ErrMissingHubConsumer) {
		t.Fatalf("missing callback: %v", err)
	}
	frozen.Consume = func(cl.BidPayment, []protocol.HubRequest) (cl.EndBlockResolution, error) {
		return cl.EndBlockResolution{Rewards: cl.Rewards{Coinbase: h.Coinbase}}, nil
	}
	for i, address := range []common.Address{frozen.Treasury, frozen.OperationsVault} {
		runtime = append(runtime, byte(vm.PUSH20))
		runtime = append(runtime, address[:]...)
		runtime = append(runtime, byte(vm.BALANCE), byte(vm.PUSH1), byte(5+i), byte(vm.SSTORE))
	}
	runtime = append(runtime, byte(vm.STOP))
	init := append([]byte{0x60, byte(len(runtime)), 0x60, 10, 0x5f, 0x39, 0x60, byte(len(runtime)), 0x5f, 0xf3}, runtime...)
	receiver := common.HexToAddress("0x1235")
	sign := func(n uint64, to *common.Address, data []byte, amount int64) *types.Transaction {
		t.Helper()
		tx := types.NewTx(&types.DynamicFeeTx{ChainID: bc.Config().ChainID, Nonce: n, GasTipCap: big.NewInt(3), GasFeeCap: big.NewInt(2 * params.GWei), Gas: 5000000, To: to, Value: big.NewInt(amount), Data: data})
		tx, err := types.SignTx(tx, types.LatestSigner(bc.Config()), key)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	txs := types.Transactions{sign(0, &receiver, nil, 17), sign(1, nil, init, 0), sign(2, &addr, nil, 0), sign(3, &addr, []byte{1}, 1)}
	fees := frozen.Fees
	run := func(txs types.Transactions) (*execution.Candidate, error) {
		return execution.ExecuteNormal(t.Context(), bc, parent, execution.CollectFrom(db.Database(), nil), h, txs, frozen)
	}
	postState := func(t *testing.T, c *execution.Candidate) *state.StateDB {
		t.Helper()
		result, err := c.StateFor(db.Database().TrieDB())
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	t.Run("state and finalization errors cannot authorize a penalty", func(t *testing.T) {
		cause := errors.New("sender state unavailable")
		src := execution.ReplayFrom(func(root common.Hash) (*state.StateDB, error) {
			return state.NewWithReader(root, db.Database(), senderReader{Reader: db.Reader(), address: sender, cause: cause})
		})
		var fault *execution.AdmissionFailure
		// The zero value on a failed read would otherwise produce a DA balance error.
		_, err := execution.ExecuteNormal(t.Context(), bc, parent, src, h, txs[:1], frozen)
		if !errors.Is(err, cause) || errors.As(err, &fault) {
			t.Fatal("read error was attributed", err)
		}
		expired, cancel := context.WithDeadline(t.Context(), time.Time{})
		defer cancel()
		if _, err := execution.ExecuteInput(expired, bc, parent, execution.CollectFrom(db.Database(), nil), h, [][]byte{{0xff}}, frozen); !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &fault) {
			t.Fatal("deadline was attributed", err)
		}
		failed := frozen
		failed.Consume = func(cl.BidPayment, []protocol.HubRequest) (cl.EndBlockResolution, error) {
			return cl.EndBlockResolution{}, &execution.TransactionError{Index: 0, Err: core.ErrNonceTooHigh, Reason: "nonce"}
		}
		// Even a typed transaction error is not an admission error after all transactions.
		_, err = execution.ExecuteNormal(t.Context(), bc, parent, execution.CollectFrom(db.Database(), nil), h, txs[:1], failed)
		if !errors.Is(err, core.ErrNonceTooHigh) || errors.As(err, &fault) {
			t.Fatal("end-block error was attributed", err)
		}
	})
	t.Run("admission order", func(t *testing.T) {
		var vectors struct {
			Ordering []struct {
				Name           string
				Raw            hexutil.Bytes
				Prefix, Suffix hexutil.Bytes
				ZeroInitcode   int
				StateNonce     uint64 `json:"stateNonce,string"`
				First          string
				Balance        uint64
				Debit          uint64
				GasDebit       uint64
			}
			FloorCap []struct {
				ZeroBytes  int
				Gas, Floor uint64
				First      string
			}
		}
		data, err := os.ReadFile("../spec/testvectors/invalid-transaction.json")
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(data, &vectors); err != nil || len(vectors.Ordering) != 43 || len(vectors.FloorCap) != 2 {
			t.Fatal(err)
		}
		fees := frozen
		fees.Price = uint256.NewInt(1)
		header := types.CopyHeader(h)
		header.BaseFee = big.NewInt(1)
		verdict := map[string]error{
			"valid":                                nil,
			"nonce":                                core.ErrNonceTooHigh,
			"transaction total gas limit exceeded": core.ErrGasLimitTooHigh,
			"tip width":                            core.ErrTipVeryHigh,
			"fee width":                            core.ErrFeeCapVeryHigh,
			"tip above cap":                        core.ErrTipAboveFeeCap,
			"fee below base":                       core.ErrFeeCapTooLow,
			"gas purchase":                         core.ErrInsufficientFunds,
			"initcode length":                      vm.ErrMaxInitCodeSizeExceeded,
			"intrinsic gas":                        core.ErrIntrinsicGas,
			"empty authorization list":             core.ErrEmptyAuthList,
			"chain ID":                             types.ErrInvalidChainId,
			"transaction signature":                types.ErrInvalidSig,
			"unsupported type":                     types.ErrTxTypeNotSupported,
			"floor gas":                            core.ErrFloorDataGas,
		}
		rules := bc.Config().Rules(h.Number, true, h.Time)
		for _, row := range vectors.FloorCap {
			data := make([]byte, row.ZeroBytes)
			floor, err := core.FloorDataGas(rules, sender, &receiver, common.U2560, data, nil)
			if err != nil || floor != row.Floor {
				t.Fatalf("floor for %d zero bytes: got %d, want %d: %v", len(data), floor, row.Floor, err)
			}
			_, _, err = core.CheckIntrinsicGas(data, nil, nil, sender, &receiver, common.U2560, row.Gas, rules, false)
			if expected, ok := verdict[row.First]; !ok || !errors.Is(err, expected) {
				t.Fatalf("floor cap for %d zero bytes: want %s, got %v", len(data), row.First, err)
			}
		}
		for _, row := range vectors.Ordering {
			expected := verdict[row.First]
			if row.ZeroInitcode != 0 {
				row.Raw = bytes.Join([][]byte{row.Prefix, make([]byte, row.ZeroInitcode), row.Suffix}, nil)
			}
			if row.StateNonce != 0 {
				expected = core.ErrNonceMax
			}
			if row.First == "transaction encoding" {
				var tx types.Transaction
				expected = tx.UnmarshalBinary(row.Raw)
				if expected == nil {
					t.Fatalf("case %s: geth decoded malformed transaction", row.Name)
				}
			}
			stateCopy := db.Copy()
			stateCopy.SetBalance(sender, uint256.NewInt(row.Balance), tracing.BalanceChangeUnspecified)
			stateCopy.SetNonce(sender, row.StateNonce, tracing.NonceChangeUnspecified)
			src := execution.ReplayFrom(func(common.Hash) (*state.StateDB, error) { return stateCopy, nil })
			// The second item must be ignored unless the first transaction is valid.
			input := [][]byte{row.Raw, {0xff}}
			_, err := execution.ExecuteInput(t.Context(), bc, parent, src, header, input, fees)
			fault, ok := errors.AsType[*execution.AdmissionFailure](err)
			if !ok {
				t.Fatalf("case %s: %v", row.Name, err)
			}
			if row.First == "valid" {
				if fault.Index != 1 {
					t.Fatal("valid transaction rejected", err)
				}
			} else {
				matches := errors.Is(err, expected)
				switch row.First {
				case "DA balance":
					matches = fault.Err.Error() == "insufficient DA balance"
				case "value width":
					matches = strings.HasPrefix(fault.Err.Error(), "value exceeds 256 bits:")
				}
				if fault.Index != 0 || fault.Reason != row.First || !matches {
					t.Fatalf("case %s: want %s, got %v (%s)", row.Name, row.First, err, fault.Reason)
				}
			}
			if row.GasDebit != 0 {
				// Inspect the actual transaction loop before the failed trial is discarded.
				var tx types.Transaction
				if err := tx.UnmarshalBinary(row.Raw); err != nil {
					t.Fatal(err)
				}
				trial := stateCopy.Copy()
				vault := new(uint256.Int).AddUint64(trial.GetBalance(fees.OperationsVault), row.Debit)
				evm := vm.NewEVM(core.NewEVMBlockContext(header, bc, &header.Coinbase), trial, bc.Config(), vm.Config{})
				candidate, err := execution.BeginNormal(t.Context(), bc, parent, types.CopyHeader(header), trial, evm, fees)
				if err == nil {
					err = execution.ApplyTransactions(candidate, evm, types.Transactions{&tx}, fees)
				}
				evm.Release()
				if !errors.Is(err, expected) || !trial.GetBalance(sender).Eq(uint256.NewInt(row.Balance-row.Debit-row.GasDebit)) || !trial.GetBalance(fees.OperationsVault).Eq(vault) {
					t.Fatalf("case %s: after %s sender=%v vault=%v error=%v", row.Name, row.First, trial.GetBalance(sender), trial.GetBalance(fees.OperationsVault), err)
				}
			}
			// Missing state takes priority over every later error, even with
			// the gas limit or fee cap visible in the signed envelope.
			reader := senderReader{Reader: db.Reader(), address: sender, cause: errors.New("missing sender proof")}
			incomplete := execution.ReplayFrom(func(root common.Hash) (*state.StateDB, error) {
				return state.NewWithReader(root, db.Database(), reader)
			})
			_, err = execution.ExecuteInput(t.Context(), bc, parent, incomplete, header, input, fees)
			if row.Debit > 0 || row.First == "DA balance" {
				if !errors.Is(err, reader.cause) || errors.As(err, &fault) {
					t.Fatalf("case %s: missing sender proof: %v", row.Name, err)
				}
			} else if !errors.As(err, &fault) || fault.Index != 0 || fault.Reason != row.First || (expected != nil && !errors.Is(err, expected)) {
				t.Fatalf("case %s: earlier envelope failure lost: %v", row.Name, err)
			}
			if row.First == "fee below base" {
				stateCopy.SetCode(sender, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
				_, err = execution.ExecuteInput(t.Context(), bc, parent, src, header, input, fees)
				if !errors.As(err, &fault) || fault.Reason != "sender code" || !errors.Is(err, core.ErrSenderNoEOA) {
					t.Fatal("sender code must precede fee checks", err)
				}
			}
			gasOverflow := errors.Is(expected, core.ErrGasLimitTooHigh)
			if gasOverflow || row.First == "fee below base" {
				reader.cause = nil
				reader.codeHash = crypto.Keccak256Hash(types.AddressToEIP7702Delegation(receiver))
				_, err = execution.ExecuteInput(t.Context(), bc, parent, incomplete, header, input, fees)
				if gasOverflow {
					if !errors.Is(err, core.ErrGasLimitTooHigh) || !errors.As(err, &fault) || fault.Index != 0 || fault.Reason != row.First {
						t.Fatalf("gas limit must precede the delegation read: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "code is not found") || errors.As(err, &fault) {
					t.Fatalf("missing delegation code: %v", err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err = execution.ExecuteInput(ctx, bc, parent, src, header, input, fees); !errors.Is(err, context.Canceled) || errors.As(err, &fault) {
				t.Fatal("canceled execution authorized a fault", err)
			}
		}
	})
	t.Run("creation receipts and block-wide log positions", func(t *testing.T) {
		emit := []byte{byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.LOG0)}
		creates := types.Transactions{sign(0, nil, bytes.Repeat(emit, 2), 0), sign(1, nil, emit, 0)}
		c, err := run(creates)
		if err != nil {
			t.Fatal(err)
		}
		r := c.Receipts[1]
		if r.ContractAddress != addr || r.TransactionIndex != 1 || r.BlockHash != c.Block.Hash() ||
			r.BlockNumber.Cmp(h.Number) != 0 || r.EffectiveGasPrice.Cmp(new(big.Int).Add(h.BaseFee, big.NewInt(3))) != 0 {
			t.Fatalf("second creation receipt: %+v", r)
		}
		if len(r.Logs) != 1 {
			t.Fatalf("second creation emitted %d logs, want 1", len(r.Logs))
		}
		log := r.Logs[0]
		if log.Index != 2 || log.TxIndex != 1 || log.TxHash != creates[1].Hash() ||
			log.BlockHash != c.Block.Hash() || log.BlockNumber != h.Number.Uint64() || log.BlockTimestamp != h.Time {
			t.Fatalf("second creation log: %+v", log)
		}
	})
	t.Run("Amsterdam selfdestruct to self preserves creation value", func(t *testing.T) {
		created := crypto.CreateAddress(sender, 0)
		candidate, err := run(types.Transactions{sign(0, nil, common.FromHex("0x30ff"), 17)})
		if err != nil {
			t.Fatal(err)
		}
		if candidate.Receipts[0].Status != types.ReceiptStatusSuccessful || postState(t, candidate).GetBalance(created).Uint64() != 17 ||
			postState(t, candidate).GetNonce(created) != 0 || len(postState(t, candidate).GetCode(created)) != 0 {
			t.Fatal("EIP-8246 retained balance or deletion mismatch")
		}
	})
	t.Run("Amsterdam selfdestruct in deployed code and creation rollback", func(t *testing.T) {
		factory := crypto.CreateAddress(sender, 0)
		// Return ADDRESS SELFDESTRUCT as runtime, then invoke it in a later transaction.
		deploy := sign(0, nil, common.FromHex("0x6130ff5f526002601ef3"), 19)
		existing, err := run(types.Transactions{deploy, sign(1, &factory, nil, 0)})
		if err != nil || existing.Receipts[1].Status != types.ReceiptStatusSuccessful || postState(t, existing).GetBalance(factory).Uint64() != 19 || !bytes.Equal(postState(t, existing).GetCode(factory), common.FromHex("0x30ff")) {
			t.Fatal("pre-existing balance or code changed", err)
		}

		// CREATE a child with 19 wei and the same selfdestructing constructor.
		// Send another 7 wei to that child before transaction finalization.
		child := crypto.CreateAddress(factory, 1)
		constructor := common.FromHex("0x6130ff5f526002601e6013f05f525f5f5f5f60075f515af1")
		for _, revert := range []bool{false, true} {
			code := constructor
			status, want := uint64(types.ReceiptStatusSuccessful), uint64(26)
			if revert {
				code = append(bytes.Clone(code), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT))
				status, want = types.ReceiptStatusFailed, 0
			}
			result, err := run(types.Transactions{sign(0, nil, code, 26)})
			if err != nil || result.Receipts[0].Status != status || postState(t, result).GetBalance(child).Uint64() != want || postState(t, result).GetNonce(child) != 0 {
				t.Fatal("post-destruction payment or reverted balance", revert, err)
			}
		}
	})
	t.Run("atomic identity synchronization", func(t *testing.T) {
		invalid := frozen
		invalid.Consume = func(cl.BidPayment, []protocol.HubRequest) (cl.EndBlockResolution, error) {
			return cl.EndBlockResolution{Rewards: cl.Rewards{Coinbase: coinbase, PaidFixedRewardGwei: 3}, Identities: []cl.IdentityUpdate{{Index: 1}, {Index: 0}}}, nil
		}
		candidate, err := execution.ExecuteNormal(t.Context(), bc, parent, execution.ReplayFrom(func(common.Hash) (*state.StateDB, error) { return db, nil }), h, nil, invalid)
		inspection := db.Copy()
		if candidate != nil || !errors.Is(err, vm.ErrExecutionReverted) || !inspection.GetBalance(coinbase).IsZero() {
			t.Fatal("identity failure retained payment", err)
		}
		if member, _, err := execution.ReadHubIdentity(inspection, frozen.Hub, 1); err != nil || member.Owner == (common.Address{}) {
			t.Fatal("identity failure retained partial deletion", err)
		}
	})
	for _, mix := range []common.Hash{{0: 1}, {31: 1}, common.BytesToHash(bytes.Repeat([]byte{255}, 32))} {
		bad := types.CopyHeader(h)
		bad.MixDigest = mix
		if _, err := execution.ExecuteNormal(t.Context(), bc, parent, execution.CollectFrom(db.Database(), nil), bad, txs, frozen); err == nil {
			t.Fatalf("accepted nonzero mix %s", mix)
		}
	}
	c, err := run(txs)
	if err != nil {
		t.Fatal(err)
	}
	other := triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil)
	defer func() { _ = other.Close() }()
	if got, err := c.StateFor(other); err == nil || got != nil {
		t.Fatal("returned mutable candidate state to an unrelated database")
	}
	post := postState(t, c)
	if !bytes.Equal(post.GetCode(addr), runtime) || post.GetBalance(receiver).Uint64() != 17 || !post.GetBalance(addr).IsZero() {
		t.Fatal("candidate code/value")
	}
	for i, want := range []common.Hash{common.BigToHash(big.NewInt(1)), common.BigToHash(big.NewInt(8)), common.BigToHash(new(big.Int).SetUint64(h.Time)), {}, common.BytesToHash(coinbase.Bytes())} {
		if got := post.GetState(addr, common.BigToHash(big.NewInt(int64(i)))); got != want {
			t.Fatalf("slot %d: %s want %s", i, got, want)
		}
	}
	if len(c.Witness.State) == 0 || len(c.Witness.Codes) == 0 || c.Witness.Headers[0].Hash() != parent.Hash() {
		t.Fatal("missing EL witness")
	}
	if _, used := c.Witness.Codes[string(img.FreshExecutionAccount(frozen.Origin).Code)]; used {
		t.Fatal("unchanged INHERIT projection executed L1Origin code")
	}
	t.Run("parent Hub identity", func(t *testing.T) {
		parentState := db.Copy()
		parentState.SetCode(frozen.Hub, []byte{0}, tracing.CodeChangeUnspecified)
		if candidate, err := execution.ExecuteNormal(t.Context(), bc, parent, execution.ReplayFrom(func(common.Hash) (*state.StateDB, error) { return parentState, nil }), h, nil, frozen); candidate != nil || err == nil || err.Error() != "unapproved Hub runtime" {
			t.Fatalf("parent Hub runtime mismatch: %v", err)
		}
	})
	mismatch := frozen
	mismatch.OriginStorageRoot = common.Hash{}
	if _, err := execution.ExecuteNormal(t.Context(), bc, parent, execution.CollectFrom(db.Database(), nil), h, nil, mismatch); err == nil || err.Error() != "L1Origin differs from authenticated parent mirror" {
		t.Fatalf("L1Origin mismatch: %v", err)
	}
	hashDB := c.Witness.MakeHashDB()
	defer func() {
		if err := hashDB.Close(); err != nil {
			t.Error(err)
		}
	}()
	trieDB := triedb.NewDatabase(hashDB, triedb.HashDefaults)
	defer func() {
		if err := trieDB.Close(); err != nil {
			t.Error(err)
		}
	}()
	witnessed, err := state.New(parent.Root, state.NewDatabase(trieDB, state.NewCodeDB(hashDB)))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := execution.ExecuteNormal(t.Context(), bc, parent, execution.ReplayFrom(func(common.Hash) (*state.StateDB, error) { return witnessed, nil }), h, txs, frozen)
	if err != nil {
		t.Fatal(err)
	}
	if replay.Block.Hash() != c.Block.Hash() {
		t.Fatalf("witness replay differs: %s want %s", replay.Block.Hash(), c.Block.Hash())
	}
	var gas, units uint64
	for i, receipt := range c.Receipts {
		if (receipt.Status == types.ReceiptStatusFailed) != (i == 3) || receipt.TxHash != txs[i].Hash() {
			t.Fatalf("receipt %d", i)
		}
		gas += receipt.GasUsed
		units += uint64(128 + len(txs[i].Data()))
	}
	beforeCall := new(big.Int).Mul(h.BaseFee, new(big.Int).SetUint64(c.Receipts[0].GasUsed+c.Receipts[1].GasUsed))
	throughCall := new(big.Int).SetUint64((3*128 + uint64(len(init))) * fees.Price.Uint64())
	if post.GetState(addr, common.BigToHash(big.NewInt(5))) != common.BigToHash(beforeCall) || post.GetState(addr, common.BigToHash(big.NewInt(6))) != common.BigToHash(throughCall) {
		t.Fatal("wrong intra-block fee visibility")
	}
	base := new(big.Int).Mul(new(big.Int).SetUint64(gas), h.BaseFee)
	da := units * fees.Price.Uint64()
	if post.GetBalance(fees.Treasury).ToBig().Cmp(base) != 0 || post.GetBalance(fees.OperationsVault).Uint64() != da || post.GetBalance(coinbase).Uint64() != gas*3 {
		t.Fatal("fee settlement")
	}
	initial := db.GetBalance(sender).ToBig()
	spend := new(big.Int).Add(base, new(big.Int).SetUint64(da+gas*3+17))
	if new(big.Int).Sub(initial, post.GetBalance(sender).ToBig()).Cmp(spend) != 0 {
		t.Fatal("sender debit")
	}
	if _, err = run(append(txs, txs[0])); !errors.Is(err, core.ErrNonceTooLow) {
		t.Fatalf("duplicate nonce: %v", err)
	}
	rules := bc.Config().Rules(h.Number, true, h.Time)
	if db.IntermediateRoot(rules) != parent.Root || db.GetNonce(sender) != 0 {
		t.Fatal("candidate mutated parent")
	}
}

func BenchmarkNormalWithoutKeyRequests(b *testing.B) {
	img := testgenesis.Approved(b)
	chain := candidateChain(b, img)
	parent := chain.CurrentHeader()
	db, err := chain.StateAt(parent.Root, parent.Number, parent.Time)
	if err != nil {
		b.Fatal(err)
	}
	native, err := img.BidState()
	if err != nil {
		b.Fatal(err)
	}
	header, err := execution.NormalHeader(chain.Config(), parent, 0, img.Commitments.GenesisBlockID, parent.Time+1, common.Address{19: 0x42}, native.Execution)
	if err != nil {
		b.Fatal(err)
	}
	key, err := crypto.ToECDSA(common.Hash{31: 3}.Bytes())
	if err != nil {
		b.Fatal(err)
	}
	recipient := common.Address{19: 0x43}
	tx, err := types.SignNewTx(key, types.LatestSigner(chain.Config()), &types.DynamicFeeTx{
		ChainID: chain.Config().ChainID, GasFeeCap: big.NewInt(2 * params.GWei), GasTipCap: big.NewInt(1),
		Gas: params.TxGas, To: &recipient, Value: big.NewInt(1),
	})
	if err != nil {
		b.Fatal(err)
	}
	frozen := img.FrozenExecution()
	frozen.Consume = func(cl.BidPayment, []protocol.HubRequest) (cl.EndBlockResolution, error) {
		return cl.EndBlockResolution{Rewards: cl.Rewards{Coinbase: header.Coinbase}}, nil
	}
	txs := types.Transactions{tx}
	b.ReportAllocs()
	for b.Loop() {
		if _, err = execution.ExecuteNormal(b.Context(), chain, parent, execution.CollectFrom(db.Database(), nil), header, txs, frozen); err != nil {
			b.Fatal(err)
		}
	}
}

func candidateChain(t testing.TB, img *genesis.Image) *core.BlockChain {
	t.Helper()
	disk := rawdb.NewMemoryDatabase()
	t.Cleanup(func() {
		if err := disk.Close(); err != nil {
			t.Error(err)
		}
	})
	testgenesis.InstallGeth(t, img, disk)
	cfg := core.DefaultConfig()
	cfg.StateScheme = rawdb.PathScheme
	bc, err := core.NewBlockChain(disk, nil, beacon.New(ethash.NewFaker()), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bc.Stop)
	return bc
}
