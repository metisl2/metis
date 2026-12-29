// Package execution runs isolated Amsterdam execution candidates.
package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/protocol"
	native "github.com/metisl2/metis/state"
)

var (
	executionCheckpointSelector = abimethod.Selector("executionCheckpoint()")
	dequeueSelector             = abimethod.Selector("dequeue()")
	resolveDepositSelector      = abimethod.Selector("resolve(uint64,address,address,uint64,bool)")
	setOriginSelector           = abimethod.Selector("setOrigin((uint64,uint64,bytes32,bytes32,bytes32,bytes32))")
)

// A zero difficulty selects geth's post-Merge opcode even when the mix digest is zero.
func validateBlockEnvironment(h *types.Header) error {
	if h.MixDigest != (common.Hash{}) || h.Difficulty == nil || h.Difficulty.Sign() != 0 {
		return errors.New("expected zero mix digest and difficulty for Metis execution")
	}
	return nil
}

// NormalHeader freezes the block environment before candidate execution.
func NormalHeader(config *params.ChainConfig, parent *types.Header, parentHeight protocol.ConsensusHeight, parentID common.Hash, timestamp uint64, beneficiary common.Address, policy protocol.ExecutionParameters) (*types.Header, error) {
	if parent.MixDigest != (common.Hash{}) || !parent.Number.IsUint64() || timestamp <= parent.Time {
		return nil, errors.New("invalid execution parent or candidate time")
	}
	limit, err := policy.NextGasLimit(parent.GasLimit)
	if err != nil {
		return nil, err
	}
	heights, err := (protocol.Heights{H: parentHeight, E: protocol.ExecutionHeight(parent.Number.Uint64())}).Next(protocol.Normal)
	if err != nil {
		return nil, err
	}
	number := new(big.Int).SetUint64(uint64(heights.E))
	if !config.IsAmsterdam(number, timestamp) {
		return nil, errors.New("candidate requires Amsterdam")
	}
	slot := uint64(heights.H)
	excess := eip4844.CalcExcessBlobGas(config, parent, timestamp)
	return &types.Header{
		ParentHash: parent.Hash(), ParentBeaconRoot: &parentID, Coinbase: beneficiary,
		Number: number, SlotNumber: &slot, Time: timestamp, MixDigest: common.Hash{},
		Difficulty: new(big.Int), UncleHash: types.EmptyUncleHash, GasLimit: limit,
		BaseFee: eip1559.CalcBaseFee(config, parent), ExcessBlobGas: &excess, BlobGasUsed: new(uint64),
	}, nil
}

// BlockSizeError is returned only with a fully reconstructed proposal.
type BlockSizeError struct{ Excess uint64 }

func (e *BlockSizeError) Error() string {
	return fmt.Sprintf("execution block exceeds RLP budget by %d bytes", e.Excess)
}

type Fees struct {
	Treasury, OperationsVault common.Address
	Price                     *uint256.Int
}

// MeterDA counts fixed envelope units and variable bytes independently of fees and signature.
func MeterDA(tx *types.Transaction, envelopeUnits uint32) (uint64, error) {
	const (
		accessAddressUnits = common.AddressLength
		storageKeyUnits    = common.HashLength
		authorizationUnits = 32 + common.AddressLength + 8 + 65
	)
	switch tx.Type() {
	case types.LegacyTxType, types.AccessListTxType, types.DynamicFeeTxType, types.SetCodeTxType:
	default:
		return 0, errors.New("unsupported transaction type")
	}
	units := uint64(envelopeUnits) + uint64(len(tx.Data()))
	for _, entry := range tx.AccessList() {
		units += uint64(accessAddressUnits + storageKeyUnits*len(entry.StorageKeys))
	}
	units += uint64(authorizationUnits * len(tx.SetCodeAuthorizations()))
	return units, nil
}

// NormalContext carries the parent-derived inputs for one NORMAL candidate.
type NormalContext struct {
	transactions TransactionReader
	Release
	// A nil price denotes validator production. Auction prices are
	// either committed or computed once from this candidate's receipts.
	PriceBid         func(types.Transactions, types.Receipts) (native.BidPayment, error)
	TraceSystemCall  func(SystemCall)
	PenaltyGwei      uint64
	ExecutionGenesis uint64
	Withdrawals      types.Withdrawals
	Fees
	Hub, Escrow, Origin common.Address
	Outbox              common.Address
	OutboxDomain        common.Hash
	Consume             func(native.BidPayment, []protocol.HubRequest) (native.EndBlockResolution, error)
	KeyReveals          []protocol.KeyRevealCommitment
	KeyRevealWitnesses  []protocol.KeyRevealSidecar
	OriginStorageRoot   common.Hash
	ParentProjection    []byte
}

type Candidate struct {
	daEnvelopeUnits        uint32
	Rewards                native.Rewards
	KeyRevealTipsWei       big.Int
	HubQueued              uint64
	KeyFees                []native.KeyRevealFeeResolution
	ExecutionGas, StateGas uint64
	traceSystemCall        func(SystemCall)
	KeyRevealWitnesses     []protocol.KeyRevealSidecar
	OriginStorageRoot      common.Hash
	ExecutionRequests      [][]byte
	Outbox                 protocol.OutboxCheckpoint
	Block                  *types.Block
	Witness                *stateless.Witness
	postState              *state.StateDB
	Header                 *types.Header
	Receipts               types.Receipts
	Accesses               *bal.ConstructionBlockAccessList
}

// StateFor returns the mutable post-state only to the owner of the backing
// trie. A preview can carry the result without gaining a database handle.
func (c *Candidate) StateFor(trie *triedb.Database) (*state.StateDB, error) {
	if trie == nil || c.postState.Database().TrieDB() != trie {
		return nil, errors.New("candidate belongs to a different execution state")
	}
	return c.postState, nil
}

// CandidateSource binds parent access to the witness lifecycle. Only the
// collecting path can start a recorder and it always opens a fresh state:
// a cached account can satisfy a read without opening the trie path.
type CandidateSource struct {
	database state.Database
	code     *state.CodeDB
	replay   func(common.Hash) (*state.StateDB, error)
}

func CollectFrom(db state.Database, code *state.CodeDB) CandidateSource {
	return CandidateSource{database: db, code: code}
}

func ReplayFrom(open func(common.Hash) (*state.StateDB, error)) CandidateSource {
	return CandidateSource{replay: open}
}

func (s CandidateSource) open(ctx context.Context, root common.Hash) (*state.StateDB, error) {
	if s.replay != nil {
		return s.replay(root)
	}
	db, err := state.New(root, s.database)
	if err != nil && s.code != nil {
		// Historical replays may need an older path layer.
		return OpenState(ctx, root, s.database, s.code)
	}
	return db, err
}

// TransactionReader provides stable envelopes from one candidate. An
// encoding error is distinct from an unavailable or inconsistent source.
type TransactionReader interface {
	TransactionCount() (int, error)
	DecodeTransaction(int) (*types.Transaction, error)
}

func transactionSlots(input TransactionReader) (types.Transactions, error) {
	if input == nil {
		return nil, errors.New("missing transaction reader")
	}
	n, err := input.TransactionCount()
	if err != nil {
		return nil, err
	}
	if n < 0 || n > protocol.MaxCandidateTransactions {
		return nil, errors.New("invalid candidate transaction count")
	}
	return make(types.Transactions, n), nil
}

// ExecuteInput decodes each transaction only after its entire prefix has run.
// Only failures accompanied by a completed read set can establish a fault.
func ExecuteInput(ctx context.Context, chain core.ChainContext, parent *types.Header, source CandidateSource, header *types.Header, input TransactionReader, frozen NormalContext) (*Candidate, error) {
	txs, err := transactionSlots(input)
	if err != nil {
		return nil, err
	}
	frozen.transactions = input
	return ExecuteNormal(ctx, chain, parent, source, header, txs, frozen)
}

// ExecuteNormal executes the EL side of a NORMAL candidate and its ordered system operations.
func ExecuteNormal(ctx context.Context, chain core.ChainContext, parent *types.Header, source CandidateSource, header *types.Header, txs types.Transactions, frozen NormalContext) (result *Candidate, err error) {
	if header.ParentHash != parent.Hash() {
		return nil, errors.New("candidate references different execution parent")
	}
	parentState, err := source.open(ctx, parent.Root)
	if err != nil {
		return nil, err
	}
	db := parentState.Copy()
	// geth records failed state reads and can return an empty value to the EVM.
	// Preserve the read error even if that value caused an earlier semantic failure.
	defer func() {
		if readErr := errors.Join(db.Error(), ctx.Err()); readErr != nil {
			result, err = nil, readErr
		}
	}()
	h := types.CopyHeader(header)
	var witness *stateless.Witness
	headers := &witnessHeaders{chain: chain, genesis: frozen.ExecutionGenesis}
	if source.replay == nil {
		witness, err = stateless.NewWitness(h, headers, false)
		if err != nil {
			return nil, err
		}
		db.StartPrefetcher("metis-candidate", witness)
		defer db.StopPrefetcher()
	}
	evm, checkAncestors := candidateEVM(chain, h, db, frozen.ExecutionGenesis, witness == nil)
	defer evm.Release()
	candidate, err := BeginNormal(ctx, chain, parent, h, db, evm, frozen)
	if err != nil {
		return nil, err
	}
	withdrawals, expectedDelta, err := candidate.executeBlockBody(evm, txs, frozen)
	var failure *TransactionError
	if err != nil {
		var ok bool
		failure, ok = errors.AsType[*TransactionError](err)
		if !ok || !failure.attributable {
			return nil, err
		}
		if err := errors.Join(db.Error(), ctx.Err()); err != nil {
			return nil, err
		}
		if witness != nil {
			// AssembleBlock normally collects even read-only paths here.
			// Keep only the proof, never this intermediate state or root.
			db.IntermediateRoot(evm.GetRules())
		}
	}
	if err := checkAncestors(); err != nil {
		return nil, err
	}
	if witness != nil {
		if err := headers.finish(witness); err != nil {
			return nil, err
		}
	}
	if failure != nil && witness != nil {
		if err := db.Error(); err != nil {
			return nil, err
		}
		end := failure.Index + 1
		failure, err = verifyAdmissionWitness(ctx, chain, parent, header, txs[:end:end], frozen, witness)
		if err != nil {
			return nil, err
		}
	}
	if failure != nil {
		return nil, &AdmissionFailure{TransactionError: failure, Witness: witness}
	}
	requestHash := types.CalcRequestsHash(candidate.ExecutionRequests)
	h.RequestsHash = &requestHash
	candidate.Block = core.AssembleBlock(chain, h, db, &types.Body{Transactions: txs, Withdrawals: withdrawals}, candidate.Receipts, candidate.Accesses)
	if err := candidate.Block.AccessList().Validate(h.GasLimit, len(txs)); err != nil {
		return nil, fmt.Errorf("invalid Amsterdam block access list: %w", err)
	}
	if err := candidate.checkSupply(parentState, expectedDelta); err != nil {
		return nil, err
	}
	candidate.OriginStorageRoot = db.GetStorageRoot(frozen.Origin)
	candidate.setReceiptBlockHash()
	if size := candidate.Block.Size(); size > params.MaxBlockSize {
		return candidate, &BlockSizeError{Excess: size - params.MaxBlockSize}
	}
	return candidate, nil
}

func candidateEVM(chain core.ChainContext, h *types.Header, db *state.StateDB, genesis uint64, stateless bool) (*vm.EVM, func() error) {
	block := core.NewEVMBlockContext(h, chain, &h.Coinbase)
	missingHash := trackMissingBlockHash(&block, genesis)
	var missingAncestor bool
	if stateless {
		trackWitnessAncestors(&block, chain, &missingAncestor)
	}
	return vm.NewEVM(block, db, chain.Config(), vm.Config{}), func() error {
		if missingAncestor || missingHash() != nil {
			return errors.New("missing BLOCKHASH ancestor in execution witness")
		}
		return nil
	}
}

// Geth can return an ancestor hash from its child header. Stateless replay
// also requires the queried header itself to appear in the witness.
func trackWitnessAncestors(block *vm.BlockContext, chain core.ChainContext, missing *bool) {
	lookup := block.GetHash
	checked := make(map[uint64]struct{})
	block.GetHash = func(number uint64) common.Hash {
		hash := lookup(number)
		if _, ok := checked[number]; !ok && hash != (common.Hash{}) {
			checked[number] = struct{}{}
			*missing = *missing || chain.GetHeader(hash, number) == nil
		}
		return hash
	}
}

func (c *Candidate) runTransactions(evm *vm.EVM, txs types.Transactions, frozen NormalContext) (native.BidPayment, error) {
	if err := c.applyTransactions(evm, txs, frozen); err != nil {
		return native.BidPayment{}, err
	}
	if frozen.PriceBid == nil {
		return native.BidPayment{}, nil
	}
	return frozen.PriceBid(txs, c.Receipts)
}

// executeBlockBody applies the user transactions, withdrawals, and end-of-block system calls in order.
func (candidate *Candidate) executeBlockBody(evm *vm.EVM, txs types.Transactions, frozen NormalContext) (types.Withdrawals, *big.Int, error) {
	accesses := candidate.Accesses
	bid, err := candidate.runTransactions(evm, txs, frozen)
	if err != nil {
		return nil, nil, err
	}
	post := uint32(len(txs) + 1) // #nosec G115 -- transaction count bounded by block gas limit.
	withdrawals := frozen.Withdrawals
	if withdrawals == nil {
		withdrawals = types.Withdrawals{}
	}
	core.ProcessWithdrawals(withdrawals, evm, post, accesses)
	expectedDelta := new(big.Int).Mul(new(big.Int).SetUint64(frozen.PenaltyGwei), big.NewInt(params.GWei))
	for _, w := range withdrawals {
		expectedDelta.Add(expectedDelta, new(big.Int).Mul(new(big.Int).SetUint64(w.Amount), big.NewInt(params.GWei)))
	}
	if err := candidate.endBlock(evm, frozen, bid, post, expectedDelta, candidate.systemCall); err != nil {
		return nil, nil, err
	}
	if err := candidate.exportOutbox(evm, frozen, post); err != nil {
		return nil, nil, err
	}
	if len(frozen.KeyReveals) > 0 {
		encoded, err := protocol.MarshalSSZ(&frozen.KeyReveals)
		if err != nil {
			return nil, nil, err
		}
		candidate.KeyRevealWitnesses = frozen.KeyRevealWitnesses
		candidate.ExecutionRequests = append(candidate.ExecutionRequests, append([]byte{protocol.KeyRevealRequestType}, encoded...))
	}
	return withdrawals, expectedDelta, nil
}

func (candidate *Candidate) exportOutbox(evm *vm.EVM, frozen NormalContext, post uint32) error {
	if frozen.Outbox == (common.Address{}) {
		return nil
	}

	raw, _, err := candidate.systemCall(evm, frozen.Outbox, executionCheckpointSelector[:], post)
	if err != nil {
		return fmt.Errorf("export Outbox checkpoint: %w", err)
	}
	if !bytes.Equal(raw, make([]byte, 96)) {
		candidate.Outbox, err = protocol.ParseOutboxRequest(raw, frozen.OutboxDomain)
		if err != nil {
			return err
		}
		candidate.ExecutionRequests = append(candidate.ExecutionRequests, append([]byte{protocol.OutboxRequestType}, raw...))
	}

	return nil
}

func (candidate *Candidate) setReceiptBlockHash() {
	for _, receipt := range candidate.Receipts {
		receipt.BlockHash = candidate.Block.Hash()
		for _, log := range receipt.Logs {
			log.BlockHash = receipt.BlockHash
		}
	}
}

type systemCaller func(*vm.EVM, common.Address, []byte, uint32) ([]byte, vm.GasBudget, error)

func (candidate *Candidate) endBlock(evm *vm.EVM, frozen NormalContext, bid native.BidPayment, post uint32, expectedDelta *big.Int, call systemCaller) error {
	prefix, _, err := call(evm, frozen.Hub, dequeueSelector[:], post)
	if err != nil {
		return fmt.Errorf("export Hub prefix: %w", err)
	}
	requests, err := frozen.Schedule.DecodeRequestPrefix(prefix)
	if err != nil {
		return err
	}
	for _, r := range requests {
		if r.EnqueuedHeight > evm.Context.SlotNum || r.EnqueuedExecutionTime > evm.Context.Time ||
			(r.EnqueuedHeight == evm.Context.SlotNum) != (r.EnqueuedExecutionTime == evm.Context.Time) {
			return errors.New("hub enqueue time differs from execution context")
		}
	}
	if frozen.Consume == nil {
		return errors.New("missing native Hub consumer")
	}
	outcomes, err := frozen.Consume(bid, requests)
	if err != nil {
		return err
	}
	exported, allocated, err := ReadHubCursors(candidate.postState, frozen.Hub)
	if err != nil {
		return err
	}
	if exported != outcomes.ConsumedSequence {
		return errors.New("inconsistent Hub export and native consumption")
	}
	candidate.HubQueued = allocated - exported
	candidate.KeyFees = outcomes.KeyRevealFees
	if err := candidate.payRewards(evm, outcomes.Rewards, post, expectedDelta); err != nil {
		return err
	}
	for _, resolution := range outcomes.Deposits {
		if err := candidate.resolveDeposit(evm, frozen.Escrow, resolution.Request, resolution.Accepted, post, expectedDelta, call); err != nil {
			return err
		}
	}
	for _, resolution := range outcomes.KeyRevealFees {
		if err := candidate.resolveKeyRevealFee(evm, frozen, resolution, post, call); err != nil {
			return fmt.Errorf("resolve key reveal fee %d: %w", resolution.Sequence, err)
		}
	}
	if err := candidate.syncSequencers(evm, frozen.Hub, outcomes.Identities, post, call); err != nil {
		return err
	}
	if len(requests) > 0 {
		candidate.ExecutionRequests = [][]byte{append([]byte{protocol.HubRequestType}, prefix...)}
	}

	return nil
}

const systemGasLimit = 5_000_000

func (candidate *Candidate) systemCall(evm *vm.EVM, addr common.Address, data []byte, post uint32) ([]byte, vm.GasBudget, error) {
	db := candidate.postState
	rules := evm.GetRules()
	db.SetTxContext(common.Hash{}, 0, post)
	db.Prepare(rules, params.SystemAddress, candidate.Header.Coinbase, &addr, vm.ActivePrecompiles(rules), nil)
	evm.SetTxContext(vm.TxContext{Origin: params.SystemAddress, GasPrice: new(uint256.Int)})
	budget := vm.NewGasBudget(systemGasLimit, params.SystemMaxSStoresPerCall*params.CostPerStateByte*params.StorageCreationSize)
	output, remaining, err := evm.Call(params.SystemAddress, addr, data, budget, common.U2560)
	candidate.Accesses.Merge(db.Finalise(rules))
	if err == nil && candidate.traceSystemCall != nil {
		candidate.traceSystemCall(SystemCall{To: addr, Input: data, Output: output, ExecutionGas: remaining.UsedExecutionGas, StateGas: remaining.UsedStateGas})
	}
	return output, remaining, err
}

func (candidate *Candidate) checkSupply(parentState *state.StateDB, expected *big.Int) error {
	// The canonical Amsterdam BAL groups all changes per address. Compare each
	// terminal balance once against the parent, including deleted accounts.
	// Expected EL balance change is penalties + principal payments + rewards - deposits.
	delta := new(big.Int)
	for _, account := range *candidate.Block.AccessList() {
		if len(account.BalanceChanges) == 0 {
			continue
		}
		delta.Sub(delta, parentState.GetBalance(account.Address).ToBig())
		delta.Add(delta, candidate.postState.GetBalance(account.Address).ToBig())
	}
	if err := parentState.Error(); err != nil {
		return err
	}
	if delta.Cmp(expected) != 0 {
		return fmt.Errorf("execution balance delta %s, expected %s", delta, expected)
	}
	return candidate.postState.Error()
}

func (candidate *Candidate) applyTransactions(evm *vm.EVM, txs types.Transactions, frozen NormalContext) error {
	pool := core.NewGasPool(candidate.Header.GasLimit)
	signer := types.MakeSigner(evm.ChainConfig(), candidate.Header.Number, candidate.Header.Time)
	for index, tx := range txs {
		// ExecuteInput owns these slots. The witness trial can reuse an
		// immutable envelope decoded from the same original on the first pass.
		// A decoding failure leaves its slot empty and is checked again.
		if tx == nil {
			if frozen.transactions == nil {
				return errors.New("missing transaction without a reader")
			}
			var err error
			tx, err = frozen.transactions.DecodeTransaction(index)
			if err != nil {
				if failure, ok := errors.AsType[*protocol.TransactionEncodingError](err); ok {
					return &TransactionError{index, failure.Err, true}
				}
				return err
			}
			if tx == nil {
				return errors.New("transaction reader returned an empty slot")
			}
			txs[index] = tx
		}
		if _, err := candidate.applyTransaction(evm, signer, tx, frozen.Fees, pool, index); err != nil {
			return err
		}
	}
	candidate.ExecutionGas, candidate.StateGas = pool.CumulativeExecution(), pool.CumulativeState()
	candidate.Header.GasUsed = pool.Used()
	return nil
}

func (candidate *Candidate) applyTransaction(evm *vm.EVM, signer types.Signer, tx *types.Transaction, fees Fees, pool *core.GasPool, index int) (*tracing.TxGasUsage, error) {
	db, h := candidate.postState, candidate.Header
	if tx.Type() == types.BlobTxType {
		return nil, &TransactionError{index, types.ErrTxTypeNotSupported, true}
	}
	msg, err := core.TransactionToMessage(tx, signer, h.BaseFee)
	if err != nil {
		// V1 signer recovery and uint256 conversion operate only on these bytes.
		return nil, &TransactionError{index, err, true}
	}
	units, err := MeterDA(tx, candidate.daEnvelopeUnits)
	if err != nil {
		return nil, &TransactionError{index, err, false}
	}
	charge, overflow := new(uint256.Int).MulOverflow(uint256.NewInt(units), fees.Price)
	accessIndex := uint32(index + 1) // #nosec G115 -- block transaction count is bounded by the gas limit.
	db.SetTxContext(tx.Hash(), index, accessIndex)
	if overflow {
		return nil, errors.New("DA charge exceeds uint256")
	}
	if db.GetBalance(msg.From).Lt(charge) {
		return nil, &TransactionError{index, errors.New("insufficient DA balance"), true}
	}
	db.SubBalance(msg.From, charge, tracing.BalanceChangeTransfer)
	db.AddBalance(fees.OperationsVault, charge, tracing.BalanceChangeTransfer)
	result, err := core.ApplyMessage(evm, msg, pool)
	if err != nil {
		return nil, &TransactionError{index, err, admissionError(err)}
	}
	base := new(big.Int).Mul(new(big.Int).SetUint64(result.UsedGas), h.BaseFee)
	db.AddBalance(fees.Treasury, uint256.MustFromBig(base), tracing.BalanceIncreaseRewardTransactionFee)
	candidate.Accesses.Merge(db.Finalise(evm.GetRules()))
	receipt := core.MakeReceipt(result, db, tx, pool.CumulativeUsed(), nil)
	// Bid pricing checks the transaction hash before block assembly. The
	// final block hash is filled in once all transactions have executed.
	receipt.DeriveFields(signer, types.DeriveReceiptContext{
		BlockNumber: h.Number.Uint64(), BlockTime: h.Time, BaseFee: h.BaseFee,
		Tx: tx, TxIndex: uint(index), GasUsed: result.UsedGas, LogIndex: db.LogCount() - uint(len(receipt.Logs)),
	})
	candidate.Receipts = append(candidate.Receipts, receipt)
	return result.GasUsage, nil
}

func (candidate *Candidate) applyOrigin(evm *vm.EVM, frozen NormalContext) (vm.GasBudget, error) {
	if frozen.ParentProjection == nil {
		return vm.GasBudget{}, nil
	}
	_, gas, err := candidate.systemCall(evm, frozen.Origin, append(setOriginSelector[:], frozen.ParentProjection...), 0)
	if err != nil {
		return gas, fmt.Errorf("apply parent L1Origin: %w", err)
	}
	return gas, nil
}

// BeginNormal prepares the exact pre-user state shared by candidate execution and fee estimates.
func BeginNormal(ctx context.Context, chain core.ChainContext, parent, h *types.Header, db *state.StateDB, evm *vm.EVM, frozen NormalContext) (*Candidate, error) {
	candidate, err := beforeOrigin(ctx, chain, parent, h, db, evm, frozen)
	if err != nil {
		return nil, err
	}
	if _, err := candidate.applyOrigin(evm, frozen); err != nil {
		return nil, err
	}
	return candidate, db.Error()
}

func beforeOrigin(ctx context.Context, chain core.ChainContext, parent, h *types.Header, db *state.StateDB, evm *vm.EVM, frozen NormalContext) (*Candidate, error) {
	if h.ParentHash != parent.Hash() || h.Number.Uint64() != parent.Number.Uint64()+1 {
		return nil, errors.New("inconsistent execution parent")
	}
	upgrades, err := frozen.ExecutionUpgrades(chain.Config(), parent, h.Time)
	if err != nil {
		return nil, err
	}
	// EIP-8246 preserves even a newly created, self-destructed account's
	// remaining balance at finalisation. Only zero-balance accounts disappear.
	// V1 therefore has no native burn. Never infer it from the BAL.
	if !evm.GetRules().IsAmsterdam {
		return nil, errors.New("unsupported native burn rules")
	}
	if err := validateBlockEnvironment(h); err != nil {
		return nil, err
	}
	if parent.MixDigest != (common.Hash{}) {
		return nil, errors.New("nonzero Metis parent mix digest")
	}
	// Verify the mirror installed by the last NORMAL (or Genesis) against the parent account.
	if db.GetStorageRoot(frozen.Origin) != frozen.OriginStorageRoot {
		return nil, errors.New("L1Origin differs from authenticated parent mirror")
	}
	db.Prepare(evm.GetRules(), params.SystemAddress, h.Coinbase, &frozen.Hub, nil, nil)
	db.SetTxContext(common.Hash{}, 0, 0)
	if err := frozen.verifyRequestContracts(db, parent.Time); err != nil {
		return nil, err
	}
	candidate := &Candidate{daEnvelopeUnits: frozen.Schedule.RulesAt(h.Time).DAEnvelopeUnits, traceSystemCall: frozen.TraceSystemCall, postState: db, Header: h, Accesses: db.Finalise(evm.GetRules()), Witness: db.Witness()}
	if err := candidate.upgradePredeploys(evm, frozen, upgrades); err != nil {
		return nil, err
	}
	accesses := core.PreExecution(ctx, h.ParentBeaconRoot, parent, chain.Config(), evm, h.Number, h.Time)
	accesses.Merge(candidate.Accesses)
	penalty := new(uint256.Int).Mul(uint256.NewInt(frozen.PenaltyGwei), uint256.NewInt(params.GWei))
	if !penalty.IsZero() {
		db.Prepare(evm.GetRules(), common.Address{}, common.Address{}, nil, nil, nil)
		db.SetTxContext(common.Hash{}, 0, 0)
		db.AddBalance(frozen.Treasury, penalty, tracing.BalanceChangeTransfer)
		accesses.Merge(db.Finalise(evm.GetRules()))
	}
	candidate.Accesses = accesses
	return candidate, nil
}

// AdmissionFailure is issued only after finishing ancestor and trie collection.
// Stateless verification consumes an existing witness and collects no new one.
type AdmissionFailure struct {
	*TransactionError
	Witness *stateless.Witness
}

func (e *AdmissionFailure) Unwrap() error { return e.TransactionError }

func admissionError(err error) bool {
	for _, fault := range []error{
		core.ErrNonceTooHigh, core.ErrNonceTooLow, core.ErrNonceMax, core.ErrGasLimitTooHigh,
		core.ErrSenderNoEOA, core.ErrTipAboveFeeCap, core.ErrFeeCapTooLow,
		core.ErrSetCodeTxCreate, core.ErrEmptyAuthList, vm.ErrMaxInitCodeSizeExceeded,
		core.ErrGasLimitReached, core.ErrInsufficientFunds, core.ErrIntrinsicGas,
		core.ErrFloorDataGas, core.ErrInsufficientFundsForTransfer,
	} {
		if errors.Is(err, fault) {
			return true
		}
	}
	return false
}

// TransactionError identifies a transaction that cannot execute in this candidate.
type TransactionError struct {
	Index        int
	Err          error
	attributable bool
}

func (e *TransactionError) Error() string { return fmt.Sprintf("tx %d: %v", e.Index, e.Err) }
func (e *TransactionError) Unwrap() error { return e.Err }
