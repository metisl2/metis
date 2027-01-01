package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

type fixedSelection struct {
	transactions [][]byte
	err          error
}

func (s fixedSelection) Select(protocol.Head, *types.Header, uint64) ([][]byte, error) {
	// The builder may compact its selection in place. Keep the fixture
	// intact for subsequent drafts and for comparing the retained prefix.
	return slices.Clone(s.transactions), s.err
}

func (f *requestHistory) selfBuild(txs ...[]byte) *protocol.Record {
	t := f.t
	t.Helper()
	parent := f.n.head
	beneficiary := common.Address(f.n.native.Validator)
	rewards := f.n.native.Custody.RewardPoolGwei
	raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Pool: fixedSelection{transactions: txs}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	if r.Validator == nil || r.Header.Kind != uint8(protocol.Normal) || len(r.SignerKeys) != 1 || r.BuildContext().Parent != parent {
		t.Fatal("wrong production")
	}
	if open, _, err := f.val.Intent(parent.H+1, protocol.OpenSigning, 1); err != nil || open != nil {
		t.Fatal("unexpected Open intent", err)
	}
	recovered, err := f.n.ResumeSignedResult(t.Context(), f.val)
	if err != nil || !bytes.Equal(raw, recovered) {
		t.Fatalf("recovered different result: %v", err)
	}
	f.installRecord(raw)
	if f.n.head.H != parent.H+1 || f.n.head.E != parent.E+1 || f.n.CurrentHeader().Coinbase != beneficiary || f.n.native.Custody.RewardPoolGwei != rewards || f.n.native.Custody.PendingPenaltyGwei != 0 {
		t.Fatal("installed incorrect execution anchor or rewards")
	}
	return r
}

func TestValidatorColdStart(t *testing.T) {
	img, source := auctionGenesis(t, 0)
	f := newRequestNodes(t, img)
	if f.n.native.HasSequencerIndex || len(f.n.native.Registered) != 0 {
		t.Fatal("nonempty genesis")
	}
	checkEmptyQualification(t, f, "fresh.qualification.json")
	r := f.selfBuild()
	if !bytes.Equal(r.OriginalInput, []byte{8, 0, 0, 0, 8, 0, 0, 0}) {
		t.Fatalf("empty candidate %x", r.OriginalInput)
	}
	txs := f.creationTransactions(1, 1000)
	client := f.rpcClient()
	var fees metisrpc.FeeEstimate
	if err := client.CallContext(t.Context(), &fees, "metis_estimateTransactionFees", fixtureAddress(f.other), hexutil.Bytes(txs[0])); err != nil {
		t.Fatal(err)
	}
	if fees.ProductionSource != "validator" || fees.Coinbase != common.Address(f.n.native.Validator) || fees.Parent != f.n.head.BlockID || fees.Height != 2 || fees.ExecutionTime < fees.EstimatedOpenTime || fees.Gas == 0 || fees.DAGasUsed == 0 {
		t.Fatalf("unexpected validator estimate %+v", fees)
	}

	f.selfBuild(txs[:3]...)
	pending := f.selfBuild(txs[3:]...)
	if f.n.native.HasSequencerIndex || requestAt(t, f.n.native, 1).Status != state.PendingKey {
		t.Fatal("premature index assignment")
	}
	restored, snapshot := restoreSnapshotAtHead(t, f.replica, pending.Header)
	if count, err := restored.native.PendingKeyCount(); err != nil || count != 1 || restored.native.HasSequencerIndex || len(snapshot.Members) != 0 || requestAt(t, restored.native, 1).Status != state.PendingKey {
		t.Fatal("snapshot lost first pending creation or invented a member", err)
	}
	db, err := restored.ExecutionChain().StateAt(restored.Head().ExecutionRoot, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if held, err := execution.ReadEscrowLiability(db, restored.frozen.Escrow); err != nil || held.CmpUint64(1000*params.GWei) != 0 {
		t.Fatal("snapshot lost pending creation Bond", held, err)
	}
	// Even without a first member, the unactivated Bond must be backed.
	short := db.Copy()
	short.SetBalance(restored.frozen.Escrow, common.U2560, tracing.BalanceChangeUnspecified)
	if err := execution.AuditHub(short, restored.frozen, restored.native, restored.Head().H, restored.CurrentHeader().Time); err == nil || err.Error() != "inconsistent Escrow liabilities" {
		t.Fatal("empty registry failed to detect missing Escrow backing", err)
	}
	key, err := crypto.ToECDSA(common.Hash{31: 10}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.admitKeyReveal(f.reveal(1, key)); err != nil || !ok {
		t.Fatal("PoP admission", err)
	}
	f.selfBuild()
	if err := restored.Import(t.Context(), f.steps[3].Record); err != nil || restored.Head() != f.n.Head() {
		t.Fatal("first activation diverged after snapshot", err)
	}
	if !f.n.native.HasSequencerIndex || f.n.native.LastSequencerIndex != 0 || requestAt(t, f.n.native, 1).Status != state.Accepted {
		t.Fatal("first allocation")
	}
	for _, h := range []string{"0x0", "0x3", "0x4"} {
		var config metisrpc.NativeConfig
		if err := client.CallContext(t.Context(), &config, "metis_getNativeConfig", h); err != nil {
			t.Fatal(err)
		}
		var usage metisrpc.KeyUsage
		if err := client.CallContext(t.Context(), &usage, "metis_getKeyUsage", common.Hash(f.n.native.Members[0].Key.KeyID), h); err != nil {
			t.Fatal(err)
		}
		if (h == "0x4") != usage.InUse || (h == "0x4") != (config.LastSequencerIndex != nil) || usage.InUse && (usage.SequencerIndex == nil || *usage.SequencerIndex != 0) {
			t.Fatalf("H%s: %+v %+v", h, config, usage)
		}
		if h == "0x0" {
			if config.ActiveSequencerIndices != nil || config.ProductionSource != nil || config.OpenTime != nil {
				t.Fatal("genesis has production data")
			}
		} else if config.ActiveSequencerIndices == nil || len(config.ActiveSequencerIndices) != 0 || config.ProductionSource == nil || *config.ProductionSource != "validator" || config.AuctionID != nil || config.WinningSequencerIndex != nil {
			t.Fatal("incorrect self build history")
		}
	}
	before := f.n.head
	if _, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{}); !errors.Is(err, rolesigner.ErrAttemptClosed) || before != f.n.head {
		t.Fatal("offline eligible member must not transfer production", err)
	}
	seq := signerWithSource(t, t.TempDir(), 10, false, img.Schedule)
	defer func() {
		if err := seq.Close(); err != nil {
			t.Error(err)
		}
	}()
	f.block(consensus.Offer{Index: 0, Signer: seq})
	f.checkProduction(source, "cold", []int{1, 1, 1, 2, 2})
}

func TestValidatorReentry(t *testing.T) {
	img, manifest := auctionGenesis(t, 1)
	f := newRequestNodes(t, img)
	f.normal(f.tx(3, f.n.frozen.Hub, 0, "exitSequencer", uint64(0)))
	txs := f.creationTransactions(1, 1000)
	f.selfBuild(txs[:3]...)
	f.selfBuild(txs[3:]...)
	if len(f.n.native.Registered) != 0 || requestAt(t, f.n.native, 2).Status != state.PendingKey {
		t.Fatal("creation must await proof of possession")
	}
	if ok, err := f.admitKeyReveal(f.creationReveals(2, 1)[0]); err != nil || !ok {
		t.Fatal("PoP admission", err)
	}
	f.selfBuild()
	if f.n.native.LastSequencerIndex != 1 || len(f.n.native.Registered) != 1 || requestAt(t, f.n.native, 2).Status != state.Accepted {
		t.Fatal("reused an exited index or lost the new member")
	}
	seq := signerWithSource(t, t.TempDir(), 10, false, img.Schedule)
	defer func() {
		if err := seq.Close(); err != nil {
			t.Error(err)
		}
	}()
	pool := f.n.native.Custody.RewardPoolGwei
	winner := common.Address(f.n.native.Members[1].Beneficiary)
	before := f.el().GetBalance(winner).ToBig()
	f.block(consensus.Offer{Index: 1, Signer: seq})
	paid := new(big.Int).Sub(f.el().GetBalance(winner).ToBig(), before)
	if f.n.CurrentHeader().Coinbase != winner || pool-f.n.native.Custody.RewardPoolGwei != 1 || paid.Cmp(big.NewInt(1_000_000_000)) != 0 {
		t.Fatal("zero-price winner must receive the 1 Gwei fixed reward", paid)
	}
	f.checkProduction(manifest, "reentry", []int{2, 1, 1, 2, 2})
}

func TestMixedProduction(t *testing.T) {
	img, manifest := auctionGenesis(t, 1)
	f := newRequestNodes(t, img)
	f.outcome(protocol.NoReveal, 0, f.seq)
	until := f.n.native.Members[0].JailUntil
	if f.n.native.Custody.PendingPenaltyGwei != 1 {
		t.Fatal("winning bid not charged")
	}
	f.selfBuild()
	f.clock = testClock(until - 1)
	auth, targets := f.n.AuctionRoster(f.clock.Now())
	if len(targets) != 0 || auth.Sequencers[0] != f.n.native.Members[0].Key {
		t.Fatal("jailed member must retain sync rights without delaying validator production")
	}
	f.selfBuild()
	f.clock = testClock(until)
	if _, targets := f.n.AuctionRoster(f.clock.Now()); len(targets) != 1 || targets[0] != 0 {
		t.Fatal("did not prepare the recovered member at Jail expiry")
	}
	f.outcome(protocol.Normal, 0, f.seq)
	f.outcome(protocol.Normal, 0, f.seq)
	f.checkProduction(manifest, "mixed", []int{2, 1, 1, 2, 2})
}

func (f *requestHistory) checkProduction(manifest *genesis.Manifest, name string, counts []int) {
	t := f.t
	t.Helper()
	img := f.n.image
	if len(f.steps) != len(counts) {
		t.Fatalf("got %d heights, want %d", len(f.steps), len(counts))
	}
	f.recordKeyRevealAuthRoots()
	var signed [][]byte
	for i, step := range f.steps {
		r, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		u, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		if len(step.AuthStatementRoots) != counts[i] || u.SignatureCount() != len(r.SignerKeys) {
			t.Fatalf("H%d: %d auth roots, %d signers", i+1, len(step.AuthStatementRoots), len(r.SignerKeys))
		}
		if name == "cold" && i == 4 && (r.Validator != nil || r.Open.Attempt != 2 || r.Winner.Bid.Amount != 0) {
			t.Fatal("expected zero-price auction after retry")
		}
		signed = append(signed, step.Record)
	}
	m, blobs, err := da.BuildBatch(signed, img.Schedule, img.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if name == "reentry" {
		if len(blobs) != 1 {
			t.Fatal("expected one reentry blob")
		}
		checkVector(t, "METIS_REENTRY_EXPORT", "da", "reentry.blob.gz", blobs[0][:])
	}
	recovered, err := da.RecoverBatch(m, blobs, img.Schedule, img.GenesisAnchorRoot())
	if err != nil || len(recovered) != len(counts) {
		t.Fatal("mixed recovery", err)
	}
	for i, raw := range recovered {
		if !sameReplayBytes(raw, signed[i]) {
			t.Fatalf("altered replay at H%d", i+1)
		}
	}
	data, err := json.Marshal(struct {
		Manifest *genesis.Manifest
		Steps    []requestStep
		Genesis  genesis.Commitments
		Batch    da.BatchManifest
		Records  []genesis.Record
	}{manifest, f.steps, img.Commitments, m, img.Records})
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_PRODUCTION_EXPORT", "production", name+".json", data)
}

func TestValidatorDraft(t *testing.T) {
	img, _ := auctionGenesis(t, 0)
	f := newRequestNodes(t, img)
	var logs bytes.Buffer
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "validator", &logs)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	poolErr := errors.New("pool unavailable")
	if _, err := f.n.ProduceBlock(metrics.Context(t.Context()), &f.clock, f.val, Production{Pool: fixedSelection{err: poolErr}}); !errors.Is(err, poolErr) || !bytes.Contains(logs.Bytes(), []byte("validator build failed")) {
		t.Fatal("unreported selection failure", err)
	}
	if saved, _, err := f.val.Intent(1, protocol.ResultSigning); err != nil || saved != nil || f.n.head.H != 0 {
		t.Fatal("failed draft reserved the height", err)
	}
	// An unfunded sender and its nonce successor must not discard the
	// independently funded sender between them.
	to := fixtureAddress(f.val)
	valid := f.tx(3, to, 1000, "")
	r := f.selfBuild(f.tx(10, to, 1, ""), valid, f.tx(10, to, 1, ""))
	var included protocol.CandidateInput
	if err := protocol.UnmarshalSSZ(&included, r.OriginalInput); err != nil || len(included.Transactions) != 1 || !bytes.Equal(included.Transactions[0], valid) {
		t.Fatal("invalid sender removal", err)
	}
	replay, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	vbuild, _ := replay.ValidatorBuild()
	vbuild.Context.OpenTime++
	replay.ResultBody = vbuild.Body(replay.DAGasPrice)
	if _, err = replay.CheckPayload(); err == nil {
		t.Fatal("accepted a payload from another build context without PoP")
	}
	// With no pending reveal an entirely invalid pool gives an empty input.
	var invalid [][]byte
	for k := byte(11); k < 18; k++ {
		invalid = append(invalid, f.tx(k, to, 1, ""))
	}
	r = f.selfBuild(invalid...)
	if !bytes.Equal(r.OriginalInput, []byte{8, 0, 0, 0, 8, 0, 0, 0}) {
		t.Fatal("draft retry did not produce an empty ordinary list")
	}
	// Even after all retries, the valid tail must be dropped but a
	// pending reveal and its system effects must survive.
	reveal := prepareDraftReveal(t, f)
	tail := f.tx(3, to, 1, "")
	r = f.selfBuild(append(invalid, tail)...)
	checkDraftActivation(t, f, r, reveal, nil)
}

func prepareDraftReveal(t *testing.T, f *requestHistory) protocol.KeyRevealCommitment {
	t.Helper()
	txs := f.creationTransactions(1, 1000)
	f.selfBuild(txs[:3]...)
	f.selfBuild(txs[3:]...)
	if requestAt(t, f.n.native, 1).Status != state.PendingKey {
		t.Fatal("missing pending creation")
	}
	key, err := crypto.ToECDSA(common.Hash{31: 10}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	reveal := f.reveal(1, key)
	if ok, err := f.admitKeyReveal(reveal); err != nil || !ok {
		t.Fatal("reveal admission", err)
	}
	refs, _ := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{reveal})
	return refs[0]
}

func checkDraftActivation(t *testing.T, f *requestHistory, r *protocol.Record, reveal protocol.KeyRevealCommitment, txs [][]byte) {
	t.Helper()
	want, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: txs, KeyReveals: []protocol.KeyRevealCommitment{reveal}})
	if err != nil || !bytes.Equal(r.OriginalInput, want) {
		t.Fatal("draft lost the reveal or changed the retained transactions", err)
	}
	if requestAt(t, f.n.native, 1).Status != state.Accepted || !f.n.native.HasSequencerIndex || f.n.native.Members[0].Key.KeyID != reveal.KeyID {
		t.Fatal("missing activation after draft retry")
	}
}

func TestValidatorBlockLimit(t *testing.T) {
	t.Parallel()
	f := newOutboxHistory(t, true)
	reveal := prepareDraftReveal(t, f)
	to := common.HexToAddress("0xb001")
	input := protocol.CandidateInput{KeyReveals: []protocol.KeyRevealCommitment{reveal}}
	// The candidate fits SSZ but the complete execution block exceeds
	// MaxBlockSize. The outbox checkpoint and activation must still run.
	const dataBytes = 128_920
	start := f.nonce[3]
	for i := range uint64(65) {
		input.Transactions = append(input.Transactions, f.resourceTx(start+i, 9_000_000, &to, make([]byte, dataBytes)))
	}
	size, err := protocol.SizeSSZ(&input)
	if err != nil {
		t.Fatal(err)
	}
	last := len(input.Transactions) - 1
	length := dataBytes + protocol.MaxCandidateBytes - size - 8
	input.Transactions[last] = f.resourceTx(start+64, 9_000_000, &to, make([]byte, length))
	if size, err = protocol.SizeSSZ(&input); err != nil || size > protocol.MaxCandidateBytes {
		t.Fatal("candidate exceeded input budget", size, err)
	}
	r := f.selfBuild(input.Transactions...)
	checkDraftActivation(t, f, r, reveal, input.Transactions[:last])
	head := f.replica.Head()
	block := f.replica.ExecutionChain().GetBlock(head.ExecutionHash, head.E)
	if block == nil || block.Size() > params.MaxBlockSize || block.Size()+uint64(len(input.Transactions[last])) <= params.MaxBlockSize {
		t.Fatal("expected exactly one oversized transaction suffix")
	}
	t.Logf("candidate bytes=%d installed=%d trimmed=%d", size, block.Size(), len(input.Transactions[last]))
}

func TestValidatorEVMReceipts(t *testing.T) {
	img, _ := auctionGenesis(t, 0)
	f := newRequestNodes(t, img)
	key, err := crypto.ToECDSA(common.Hash{31: 3}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	const gas = 250000
	create := func(code []byte) []byte {
		tx, err := types.SignNewTx(key, types.LatestSigner(f.n.config), &types.DynamicFeeTx{
			ChainID: f.n.config.ChainID, Nonce: f.nonce[3], GasFeeCap: big.NewInt(2000000000),
			GasTipCap: big.NewInt(1), Gas: gas, Data: code,
		})
		if err != nil {
			t.Fatal(err)
		}
		f.nonce[3]++
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	// Return the actual block beneficiary as runtime code. The next two
	// creations revert explicitly and exhaust gas in a loop, respectively.
	coinbase := create([]byte{0x41, 0x5f, 0x52, 0x60, 20, 0x60, 12, 0xf3})
	revert := create([]byte{0x5f, 0x5f, 0xfd})
	exhaust := create([]byte{0x5b, 0x5f, 0x56})
	f.selfBuild(coinbase, revert, exhaust, f.tx(3, fixtureAddress(f.val), 1, ""))
	h := f.replica.Head()
	receipts := rawdb.ReadReceipts(f.replica.el, h.ExecutionHash, h.E, f.replica.CurrentHeader().Time, f.replica.config)
	if len(receipts) != 4 || receipts[0].Status != 1 || receipts[1].Status != 0 || receipts[1].GasUsed >= gas || receipts[2].Status != 0 || receipts[2].GasUsed != gas || receipts[3].Status != 1 {
		t.Fatal("ordinary failures must retain receipts and nonce order", receipts)
	}
	if !bytes.Equal(f.el().GetCode(receipts[0].ContractAddress), common.Address(f.n.native.Validator).Bytes()) {
		t.Fatal("incorrect COINBASE")
	}
}

func TestValidatorOutbox(t *testing.T) {
	f := newOutboxHistory(t, true)
	n := f.n
	outbox := n.frozen.Outbox
	parent := n.Head()
	// A failed post-transaction checkpoint is a system failure. Even an
	// otherwise valid empty draft cannot reserve the Result slot.
	n.frozen.Outbox = n.frozen.Hub
	_, err := n.ProduceBlock(t.Context(), &f.clock, f.val, Production{})
	n.frozen.Outbox = outbox
	if err == nil || !strings.Contains(err.Error(), "export Outbox checkpoint") || n.Head() != parent {
		t.Fatal("checkpoint failure did not stop production", err)
	}
	if intent, _, err := f.val.Intent(parent.H+1, protocol.ResultSigning); err != nil || intent != nil {
		t.Fatal("reserved a failed system transition", err)
	}

	domain, capacity, ok := n.image.OutboxProfile()
	if !ok {
		t.Fatal("missing Outbox profile")
	}
	target := common.HexToAddress("0xb001")
	payload := []byte("validator")
	data, err := fixtureContractABI(t, "L2Outbox").Pack("sendGeneric", target, payload, uint64(50000), n.frozen.OutboxDomain, uint64(1))
	if err != nil {
		t.Fatal(err)
	}
	tx := f.signedTxWei(3, outbox, big.NewInt(1), data)
	r := f.selfBuild(tx)
	var input protocol.CandidateInput
	if err := protocol.UnmarshalSSZ(&input, r.OriginalInput); err != nil || len(input.Transactions) != 1 || !bytes.Equal(input.Transactions[0], tx) {
		t.Fatal("bridge transaction changed", err)
	}
	h := f.replica.Head()
	receipts := rawdb.ReadReceipts(f.replica.el, h.ExecutionHash, h.E, f.replica.CurrentHeader().Time, f.replica.config)
	if len(receipts) != 1 || receipts[0].Status != types.ReceiptStatusSuccessful {
		t.Fatal("failed bridge transaction", receipts)
	}
	tree, err := imt.NewEpoch(capacity)
	if err != nil {
		t.Fatal(err)
	}
	for _, log := range receipts[0].Logs {
		if log.Address != outbox || len(log.Topics) == 0 || log.Topics[0] != bridge.MessageAppendedID {
			continue
		}
		env, ids, raw, err := bridge.DecodeAppendLog(domain, log.Topics, log.Data)
		if err != nil || env.SourceNonce != 0 || env.FeeVersion != 1 || env.FeeAmount.Cmp(big.NewInt(1)) != 0 {
			t.Fatal("invalid append", err)
		}
		_, call, _, err := bridge.DecodeGeneric(domain, env.SourceNonce, raw)
		if err != nil || call.Target != target || call.TargetGas != 50000 || !bytes.Equal(call.Data, payload) {
			t.Fatal("wrong bridge message", err)
		}
		if err := tree.Append(ids.Leaf); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint, err := f.replica.InstalledOutbox(h)
	if err != nil || !checkpoint.Present || checkpoint.Count != 1 || checkpoint.Root != tree.Root() {
		t.Fatal("execution request differs from append receipt", err)
	}
}

func TestCrossSourceConflict(t *testing.T) {
	img, _ := auctionGenesis(t, 1)
	f := newRequestNodes(t, img)
	f.outcome(protocol.NoReveal, 0, f.seq)
	parent := f.n.head
	// The same parent supports an earlier self build and a later auction
	// when the only member becomes eligible again.
	o, err := f.n.open(f.n.native.Members[0].JailUntil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.n.round().ProductionHeaders(o.Context(), nil); !errors.Is(err, consensus.ErrEligibleSequencer) {
		t.Fatal("Validator at jail expiry", err)
	}
	plan, err := f.n.PublicPlan(o.PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	observed := protocol.PublicAuction{Open: o, Plan: plan, OpenSignature: auctionTestSignature(t, f.val, protocol.OpenSigning, &o)}
	invalid := observed
	invalid.OpenSignature = bytes.Clone(observed.OpenSignature)
	invalid.OpenSignature[0] ^= 1
	if err = f.replica.ObservePublicAuction(nil, &observed); err != nil {
		t.Fatal(err)
	}
	raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	t.Run("signed recovery checks observed Open", func(t *testing.T) {
		dst := installed(t, t.TempDir(), img)
		defer func() { _ = dst.Close() }()
		if err := dst.Import(t.Context(), f.steps[0].Record); err != nil {
			t.Fatal(err)
		}
		if err := dst.ObserveSignedOpen(&protocol.SignedOpen{Open: o, Signature: observed.OpenSignature}); err != nil {
			t.Fatal(err)
		}
		recovered, err := dst.ResumeSignedResult(t.Context(), f.val)
		if !errors.Is(err, consensus.ErrSafetyHalt) || recovered != nil || !dst.Halted() || dst.Head() != parent {
			t.Fatal("resumed a signed self build over a verified Open", err)
		}
		evidence, err := storage.ReadConflictEvidence(dst.cl)
		if err != nil || !bytes.Contains(evidence, observed.OpenSignature) || !bytes.Contains(evidence, raw) {
			t.Fatal("missing signed Open or original Result", err)
		}
	})
	t.Run("unsigned Validator Result and verified recovery Notice", func(t *testing.T) {
		dst := installed(t, t.TempDir(), img)
		src := installed(t, t.TempDir(), img)
		local := signerWithSource(t, t.TempDir(), 1, true, img.Schedule)
		other := signerWithSource(t, t.TempDir(), 1, true, img.Schedule)
		defer func() { _ = errors.Join(dst.Close(), src.Close(), local.Close(), other.Close()) }()
		for _, n := range []*Node{dst, src} {
			if err := n.Import(t.Context(), f.steps[0].Record); err != nil {
				t.Fatal(err)
			}
		}
		clock := testClock(parent.Time)
		interruptResultReservation(t, dst, nil, &clock, local, consensus.Offer{})
		local.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
			t.Fatalf("retried signing after a verified Notice: %s %s", p, stage)
		}
		// An independent journal opens at Jail expiry and recovers a
		// missed delivery. Only its Notice chain has been signed so far.
		clock = testClock(o.OpenTime)
		offer := interruptFirstDelivery(t, src, nil, &clock, other, f.seq)
		var notice *protocol.PublicAuction
		publish := func(a protocol.PublicAuction) { notice = &a }
		interruptResultReservation(t, src, publish, &clock, other, offer)
		if notice == nil || notice.Recovery.Notice == nil {
			t.Fatal("missing recovery Notice")
		}
		if err := dst.ObservePublicAuction(nil, notice); err != nil {
			t.Fatal(err)
		}
		if _, err := dst.ProduceBlock(t.Context(), &clock, local, Production{}); err == nil || errors.Is(err, consensus.ErrSafetyHalt) || dst.Halted() || dst.Head() != parent {
			t.Fatal("unsigned self build must await reconciliation", err)
		}
	})
	t.Run("unsigned Open requires reconciliation", func(t *testing.T) {
		dir, journal := t.TempDir(), t.TempDir()
		dst := installed(t, dir, img)
		val := signerWithSource(t, journal, 1, true, img.Schedule)
		defer func() { _ = dst.Close(); _ = val.Close() }()
		if err := dst.Import(t.Context(), f.steps[0].Record); err != nil {
			t.Fatal(err)
		}
		if err := dst.CheckSigningHistory(val); err != nil {
			t.Fatal(err)
		}
		val.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
			if p == protocol.OpenSigning && stage == "intent" {
				panic("reserve Open")
			}
		}
		func() {
			defer func() {
				if recover() != "reserve Open" {
					t.Fatal("Open reservation was not interrupted")
				}
			}()
			_, _ = val.SignOpen(t.Context(), &o, plan)
		}()
		// The signed record authenticates the Result even when the local
		// off-chain public key is temporarily unavailable.
		key := dst.native.ValidatorKey
		pub, err := dst.PublicKey(key)
		if err != nil {
			t.Fatal(err)
		}
		(&requestHistory{t: t, n: dst}).removePublicKey(key)
		if _, err := dst.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, val, nil, nil); !errors.Is(err, storage.ErrConflictingSigningIntent) || errors.Is(err, consensus.ErrSafetyHalt) || dst.Halted() || dst.Head() != parent {
			t.Fatal("unsigned intent incorrectly treated as signed evidence", err)
		}
		if err := dst.RetainPublicKey(key, pub); err != nil {
			t.Fatal(err)
		}
		checkPaused := func() {
			t.Helper()
			val.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				t.Fatalf("resumed signing over a verified Result: %s %s", p, stage)
			}
			clock := testClock(o.OpenTime)
			_, err := dst.ProduceBlock(t.Context(), &clock, val, Production{})
			if err == nil || errors.Is(err, consensus.ErrSafetyHalt) || dst.Halted() || dst.Head() != parent {
				t.Fatal("unresolved Open must pause production at the parent", err)
			}
		}
		checkPaused()
		if err := dst.Close(); err != nil {
			t.Fatal(err)
		}
		if err := val.Close(); err != nil {
			t.Fatal(err)
		}
		dst, err = OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		val = signerWithSource(t, journal, 1, true, img.Schedule)
		checkPaused()
		// A node that installed the same history while the signer was
		// disconnected must pause on reattachment, too.
		offline := installed(t, t.TempDir(), img)
		defer func() { _ = offline.Close() }()
		for _, record := range [][]byte{f.steps[0].Record, raw} {
			if err := offline.Import(t.Context(), record); err != nil {
				t.Fatal(err)
			}
		}
		clock := testClock(o.OpenTime)
		if _, err := offline.ProduceBlock(t.Context(), &clock, val, Production{}); !errors.Is(err, storage.ErrConflictingSigningIntent) || errors.Is(err, consensus.ErrSafetyHalt) || offline.Halted() {
			t.Fatal("reattaching an unsigned intent must only pause", err)
		}
		if err := dst.CheckSigningHistory(val); err != nil {
			t.Fatal(err)
		}
		// Simulate a signed response to the interrupted request arriving later.
		val.OnSigningStage = nil
		sig, err := val.SignOpen(t.Context(), &o, plan)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dst.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, val, nil, nil); !errors.Is(err, consensus.ErrSafetyHalt) {
			t.Fatal("signed conflict ignored", err)
		}
		evidence, err := storage.ReadConflictEvidence(dst.cl)
		if err != nil || !bytes.Contains(evidence, sig) {
			t.Fatal("missing signed authorization", err)
		}
		if err := offline.CheckSigningHistory(val); !errors.Is(err, consensus.ErrSafetyHalt) || !offline.Halted() {
			t.Fatal("reattaching a signed conflict must halt", err)
		}
		evidence, err = storage.ReadConflictEvidence(offline.cl)
		if err != nil || !bytes.Contains(evidence, sig) {
			t.Fatal("installed history lost signed authorization", err)
		}
	})
	for _, proof := range []bool{false, true} {
		dir := t.TempDir()
		dst := installed(t, dir, img)
		if err = dst.Import(t.Context(), f.steps[0].Record); err != nil {
			t.Fatal(err)
		}
		if proof {
			err = dst.ObserveSignedOpen(&protocol.SignedOpen{Open: o, Signature: observed.OpenSignature})
		} else {
			err = dst.ObservePublicAuction(nil, &observed)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err = dst.Close(); err != nil {
			t.Fatal(err)
		}
		// The upgrade affects the later auction Open but not the earlier
		// self build. A stale observation must pause, without a durable halt.
		updated := *img
		updated.Schedule = upgradeSchedule(t, img.Execution.Timestamp, o.ExecutionTime, o.ExecutionTime+10)
		dst, err = OpenNode(dir, &updated)
		if err != nil {
			t.Fatal(err)
		}
		install := func() error {
			_, err := dst.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, nil, nil, nil)
			return err
		}
		if proof {
			j, err := da.InstalledSignatureJournal(t.Context(), 2, 2, 1, img.Schedule, f.n.Records())
			if err != nil {
				t.Fatal(err)
			}
			route := common.Hash{1}
			a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: route, VerifyingKeyID: route, FormatID: route, PublicValues: j.Bytes(), Proof: []byte{2}}
			load := func(h uint64) (EvidenceHeight, error) {
				r, err := f.n.Records().InstalledReplay(h)
				if err != nil {
					return EvidenceHeight{}, err
				}
				b, err := f.n.ExportBundle(h)
				return EvidenceHeight{Record: r, Witness: b.Witness, Source: b.Source}, err
			}
			install = func() error { return dst.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &a, load) }
			if err = install(); err == nil || dst.Halted() || dst.Head() != parent {
				t.Fatal("invalid proof", err)
			}
			a.Proof = []byte{1}
		}
		want := updated.Schedule.CheckOpen(&o)
		if err := install(); err == nil || want == nil || !strings.Contains(err.Error(), want.Error()) || dst.Halted() || dst.Head() != parent {
			t.Fatalf("proof=%t: expected version conflict %v without halt, got %v", proof, want, err)
		}
		if err := dst.Close(); err != nil {
			t.Fatal(err)
		}
		// Restoring the original schedule must still find the signed Open.
		dst, err = OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		if err = install(); !errors.Is(err, consensus.ErrSafetyHalt) {
			t.Fatalf("proof=%t: lost retained auction conflict: %v", proof, err)
		}
		evidence, err := storage.ReadConflictEvidence(dst.cl)
		if err != nil || len(evidence) == 0 || !dst.Halted() || dst.Head() != parent {
			t.Fatal("lost conflict across restart", err)
		}
		if err = dst.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err = f.n.ObserveInstalledAuction(&invalid); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("unauthenticated delayed Open", err)
	}
	if err = f.n.ObserveInstalledAuction(&observed); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("delayed Open", err)
	}
	if _, err = f.replica.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, nil, &observed, nil); !errors.Is(err, consensus.ErrSafetyHalt) || f.replica.head != parent {
		t.Fatal("conflicting observed Open", err)
	}
	for _, n := range []*Node{f.n, f.replica} {
		evidence, err := storage.ReadConflictEvidence(n.cl)
		if err != nil || !bytes.Contains(evidence, observed.OpenSignature) {
			t.Fatal("missing signed conflict evidence", err)
		}
	}
}

func TestValidatorVersionRecovery(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 0)
	start := img.Execution.Timestamp
	img.Schedule = upgradeSchedule(t, start, start+1, start+10)
	dir, keys := t.TempDir(), t.TempDir()
	n := installed(t, dir, img)
	old := signerWithSource(t, keys, 1, true, img.Schedule)
	clock := testClock(start)
	interruptResultReservation(t, n, nil, &clock, old, consensus.Offer{})
	header, materials, err := old.Intent(1, protocol.ResultSigning)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := rolesigner.DecodeResultMaterials(header, materials)
	if err != nil {
		t.Fatal(err)
	}
	c := decision.Record.BuildContext()
	if c.OpenTime != start || c.ExecutionTime != start+1 || c.ProtocolVersion != 2 || decision.Record.Validator == nil {
		t.Fatal("wrong activation context", c)
	}
	if err := errors.Join(n.Close(), old.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	wrong := signerWithSource(t, keys, 1, true, upgradeSchedule(t, start, start+5, start+10))
	if err := reopened.CheckSigningHistory(wrong); !errors.Is(err, storage.ErrConflictingSigningIntent) || !strings.Contains(err.Error(), "signed V2 scheduled V1") {
		t.Fatal("accepted reserved result under a different schedule", err)
	}
	if err := wrong.Close(); err != nil {
		t.Fatal(err)
	}
	validator := signerWithSource(t, keys, 1, true, img.Schedule)
	defer func() {
		if err := errors.Join(reopened.Close(), validator.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock = testClock(start + 10)
	raw, err := reopened.ProduceBlock(t.Context(), &clock, validator, Production{})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := protocol.DecodeRecord(raw)
	if err != nil || recovered.Header != decision.Record.Header || recovered.BuildContext() != c || !bytes.Equal(recovered.OriginalInput, decision.Record.OriginalInput) {
		t.Fatal("changed reserved result", err)
	}
	if err = reopened.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	next, err := reopened.ProduceBlock(t.Context(), &clock, validator, Production{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(next)
	if err != nil || r.BuildContext().ProtocolVersion != 3 || r.BuildContext().Parent != reopened.head {
		t.Fatal("successor failed to activate", err)
	}
	if _, _, err := da.BuildBatch([][]byte{raw, next}, img.Schedule, img.GenesisAnchorRoot(), nil); err == nil {
		t.Fatal("mixed protocol versions in one batch")
	}
}

func TestValidatorHandover(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 0)
	start := img.Execution.Timestamp
	img.Schedule = upgradeSchedule(t, start, start+30, start+60)
	f := newRequestNodes(t, img)
	prior := f.val
	next := signerWithSource(t, t.TempDir(), 9, true, img.Schedule)
	defer func() {
		if err := next.Close(); err != nil {
			t.Error(err)
		}
	}()
	nextKey := fixtureFor(next).key
	nextBeneficiary := common.HexToAddress("0x1eff47bc3a10a45d4b230b5d10e37751fe6aa718")
	oldBeneficiary := common.Address(f.n.native.Validator)
	tip := big.NewInt(37)
	f.selfBuild(f.tx(3, nextBeneficiary, 40_000_000, ""), f.txWei(4, f.n.frozen.Hub, new(big.Int).Add(f.keyRevealCharge(), tip), "appointValidator", nextBeneficiary, hubKeyReveal{f.keyID(testkeys.PublicKey(nextKey)), nextBeneficiary, tip}))
	if _, err := f.n.ProduceBlock(t.Context(), &f.clock, next, Production{}); err == nil {
		t.Fatal("successor produced before activation")
	}
	if ok, err := f.admitKeyReveal(f.reveal(1, nextKey)); err != nil || !ok {
		t.Fatal("new Validator reveal", err)
	}
	before := f.el().GetBalance(oldBeneficiary).ToBig()
	r := f.selfBuild()
	after := f.el().GetBalance(oldBeneficiary).ToBig()
	if after.Sub(after, before).Cmp(tip) != 0 || f.n.CurrentHeader().Coinbase != oldBeneficiary || len(r.SignerKeys) != 1 || r.BuildContext().ValidatorKeyID != prior.Key().ID(protocol.NetworkInstanceID(img.NetworkInstanceID())) {
		t.Fatal("incorrect outgoing beneficiary or signature")
	}

	// Restart at the parent with the outgoing signature already durable. Cross
	// the activation boundary before recovery, then interrupt joint installation.
	dir := t.TempDir()
	recovering := installed(t, dir, img)
	if err := recovering.Import(t.Context(), f.steps[0].Record); err != nil {
		t.Fatal(err)
	}
	f.clock = testClock(start + 30)
	signed, err := recovering.ProduceBlock(t.Context(), &f.clock, prior, Production{})
	if err != nil || !bytes.Equal(signed, f.steps[1].Record) || r.BuildContext().ProtocolVersion != 1 {
		t.Fatal("handover signature or version changed on restart", err)
	}
	const stop = "handover interrupted"
	recovering.afterSync = func(stage string) {
		if stage == "execution" {
			panic(stop)
		}
	}
	func() {
		defer func() {
			if recover() != stop {
				t.Fatal("handover did not reach the execution commit")
			}
		}()
		_ = recovering.Import(t.Context(), signed)
	}()
	if err := recovering.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	if reopened.Head() != f.n.Head() || reopened.RouteAuthority().Validator != next.Key().Record(protocol.NetworkInstanceID(img.NetworkInstanceID())) {
		t.Fatal("joint recovery changed the settlement or transport authority")
	}
	if _, err := reopened.ProduceBlock(t.Context(), &f.clock, prior, Production{}); err == nil {
		t.Fatal("retired Validator kept producing")
	}
	f.n, f.val = reopened, next
	r = f.selfBuild()
	if f.n.CurrentHeader().Coinbase != nextBeneficiary || r.BuildContext().ProtocolVersion != 2 || r.BuildContext().ValidatorKeyID != next.Key().ID(protocol.NetworkInstanceID(img.NetworkInstanceID())) {
		t.Fatal("wrong successor version, key or beneficiary")
	}
}

// Both journals contain the same signed auction, though the Validator
// never completed its Result and the winner also has a local Bid.
func TestCrossSourceJournalRecovery(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 1)
	f := newRequestNodes(t, img)
	f.outcome(protocol.NoReveal, 0, f.seq)
	parent := f.n.Head()
	validator := signerWithSource(t, t.TempDir(), 1, true, img.Schedule)
	defer func() { _ = validator.Close() }()
	var auction protocol.PublicAuction
	publish := func(a protocol.PublicAuction) { auction = a }
	clock := testClock(f.n.native.Members[0].JailUntil)
	interruptResultReservation(t, f.replica, publish, &clock, validator, consensus.Offer{
		Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1},
	})
	if len(auction.OpenSignature) == 0 || len(auction.SelectionSignature) == 0 {
		t.Fatal("expected authenticated Open and Selection")
	}
	// At the earlier time the same parent still has no eligible member.
	raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	replay, err := f.n.Records().InstalledReplay(parent.H + 1)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := protocol.MarshalSSZ(&replay)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []struct {
		name   string
		signer *rolesigner.Signer
	}{{"validator", validator}, {"winner", f.seq}} {
		for _, path := range []string{"live", "reattach"} {
			t.Run(role.name+"/"+path, func(t *testing.T) {
				dst := installed(t, t.TempDir(), img)
				defer func() { _ = dst.Close() }()
				if err := dst.Import(t.Context(), f.steps[0].Record); err != nil {
					t.Fatal(err)
				}
				wantHead, wantResult := parent, raw
				var err error
				if path == "live" {
					_, err = dst.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, role.signer, nil, nil)
				} else {
					if err := dst.Import(t.Context(), raw); err != nil {
						t.Fatal(err)
					}
					wantHead, wantResult = f.n.Head(), canonical
					err = dst.CheckSigningHistory(role.signer)
				}
				if !errors.Is(err, consensus.ErrSafetyHalt) || !dst.Halted() || dst.Head() != wantHead {
					t.Fatal("signed authorization must halt at the last published head", err)
				}
				evidence, err := storage.ReadConflictEvidence(dst.cl)
				if err != nil || !bytes.Contains(evidence, auction.OpenSignature) || !bytes.Contains(evidence, auction.SelectionSignature) || !bytes.Contains(evidence, wantResult) {
					t.Fatal("conflict omitted the signed auction or authenticated result", err)
				}
			})
		}
	}
}

// A synthetic last-index leaf exercises exhaustion without constructing
// 2^64 retired identities. The transaction, request, proof and RPC are real.
func TestValidatorIndexExhaustion(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 0)
	f := newRequestNodes(t, img)
	for _, n := range []*Node{f.n, f.replica} {
		n.native.HasSequencerIndex = true
		n.native.LastSequencerIndex = math.MaxUint64
		if err := n.native.RestoreCommitments(); err != nil {
			t.Fatal(err)
		}
		n.head.ConsensusRoot = common.Hash(n.native.Tree.Root())
		if err := n.publishInstalledView(); err != nil {
			t.Fatal(err)
		}
	}
	// Pin the synthetic boundary in an installed parent before querying its successor.
	f.selfBuild()
	f.selfBuild(f.creationTransactions(1, 1000)...)
	rec := requestAt(t, f.n.native, 1)
	if rec.Status != state.Rejected || rec.RejectionReason != state.IndexExhausted || len(f.n.native.Registered) != 0 {
		t.Fatalf("unexpected creation result %+v", rec)
	}
	client := f.rpcClient()
	var cfg metisrpc.NativeConfig
	if err := client.CallContext(t.Context(), &cfg, "metis_getNativeConfig", "0x2"); err != nil || cfg.LastSequencerIndex == nil || *cfg.LastSequencerIndex != math.MaxUint64 {
		t.Fatal("lost last permanent index", err, cfg.LastSequencerIndex)
	}
	var item metisrpc.Request
	if err := client.CallContext(t.Context(), &item, "metis_getRequest", "0x1", "0x2"); err != nil || item.RejectionReason == nil || *item.RejectionReason != "INDEX_EXHAUSTED" || item.ID != rec.ID {
		t.Fatal("exhaustion not reported", err, item.RejectionReason)
	}
	wire, err := protocol.MarshalSSZ(&rec)
	if err != nil || len(wire) != 155 || wire[154] != 6 {
		t.Fatal("wrong rejection encoding", err)
	}
	data, err := json.Marshal(struct {
		Step        requestStep
		Disposition hexutil.Bytes
	}{f.steps[1], wire})
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_COMBINED_EXPORT", "origin-queue-minbond", "index-exhausted.json", data)
}

// A pending Notice cannot undo the signatures which authorized its Selection.
// Exercise the first reservation and a retry with a completed previous round.
func TestInterruptedNoticeConflict(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"reattach", "live"} {
		t.Run(path, func(t *testing.T) {
			img, _ := auctionGenesis(t, 1)
			f := newRequestNodes(t, img)
			f.outcome(protocol.NoReveal, 0, f.seq)
			journal := t.TempDir()
			v := signerWithSource(t, journal, 1, true, img.Schedule)
			var a protocol.PublicAuction
			publish := func(update protocol.PublicAuction) { a = update }
			clock := testClock(f.n.native.Members[0].JailUntil)
			interruptFirstDelivery(t, f.replica, publish, &clock, v, f.seq)
			if err := f.n.VerifyPublicAuction(&a); err != nil || len(a.SelectionSignature) == 0 {
				t.Fatal("missing authenticated Selection", err)
			}
			notice, err := protocol.NewRecoveryNotice(a.Open, a.Selection, 1, clock.Now())
			if err != nil {
				t.Fatal(err)
			}
			var prior protocol.NativeSignature
			if path == "live" {
				prior, err = v.SignNotice(t.Context(), &notice)
				if err != nil {
					t.Fatal(err)
				}
				notice, err = protocol.NewRecoveryNotice(a.Open, a.Selection, 2, notice.RevealDeadline+1)
				if err != nil {
					t.Fatal(err)
				}
			}
			const stop = "Notice reserved"
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.NoticeSigning && stage == "intent" {
					panic(stop)
				}
			}
			func() {
				defer func() {
					if recover() != stop {
						t.Fatal("did not interrupt Notice reservation")
					}
				}()
				_, _ = v.SignNotice(t.Context(), &notice)
			}()
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			v = signerWithSource(t, journal, 1, true, img.Schedule)
			defer func() { _ = v.Close() }()
			raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			dst := installed(t, dir, img)
			if err := dst.Import(t.Context(), f.steps[0].Record); err != nil {
				t.Fatal(err)
			}
			if path == "reattach" {
				if err := dst.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
			}
			head := dst.Head()
			if path == "reattach" {
				err = dst.CheckSigningHistory(v)
			} else {
				_, err = dst.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, v, nil, nil)
			}
			if !errors.Is(err, consensus.ErrSafetyHalt) || !dst.Halted() || dst.Head() != head {
				t.Fatal("signed auction and self build must halt", err)
			}
			if err := dst.Close(); err != nil {
				t.Fatal(err)
			}
			dst, err = OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dst.Close() }()
			evidence, err := storage.ReadConflictEvidence(dst.cl)
			if err != nil || !dst.Halted() || dst.Head() != head {
				t.Fatal("lost conflict on restart", err)
			}
			intent, err := protocol.MarshalSSZ(&notice)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(evidence, a.OpenSignature) || !bytes.Contains(evidence, a.SelectionSignature) ||
				!bytes.Contains(evidence, intent) || !bytes.Contains(evidence, prior) {
				t.Fatal("missing authorization or outstanding Notice in evidence")
			}
		})
	}
}

func TestInstalledValidatorSchedule(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"validator", "auction"} {
		t.Run(source, func(t *testing.T) {
			members := 0
			if source == "auction" {
				members = 1
			}
			img, _ := auctionGenesis(t, members)
			f := newRequestNodes(t, img)
			if members != 0 {
				f.outcome(protocol.NoReveal, 0, f.seq)
			} else {
				f.clock += 6
			}
			journal := t.TempDir()
			old := signerWithSource(t, journal, 1, true, img.Schedule)
			raw, err := f.n.ProduceBlock(t.Context(), &f.clock, old, Production{})
			if err != nil {
				t.Fatal(err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			frozen, err := protocol.DecodeRecord(raw)
			if err != nil || frozen.Validator == nil {
				t.Fatal("expected a signed self build", err)
			}
			updated := *img
			at := frozen.Header.ExecutionTime
			updated.Schedule = upgradeSchedule(t, img.Execution.Timestamp, at, at+100)
			want := updated.Schedule.CheckProduction(frozen.BuildContext(), 0)
			if want == nil {
				t.Fatal("schedule must invalidate the local duty")
			}

			dir := t.TempDir()
			dst := installed(t, dir, &updated)
			for _, step := range f.steps {
				if err := dst.Import(t.Context(), step.Record); err != nil {
					t.Fatal(err)
				}
			}
			check := func() {
				t.Helper()
				v := signerWithSource(t, journal, 1, true, updated.Schedule)
				defer func() { _ = v.Close() }()
				head := dst.Head()
				err := dst.CheckSigningHistory(v)
				if !errors.Is(err, storage.ErrConflictingSigningIntent) || !strings.Contains(err.Error(), want.Error()) ||
					errors.Is(err, consensus.ErrSafetyHalt) || dst.Halted() || dst.Head() != head {
					t.Fatalf("H%d should pause for %v, got %v", head.H, want, err)
				}
			}
			check()
			// Install an independently signed decision with the signer offline.
			clock := testClock(img.Execution.Timestamp)
			var offers []consensus.Offer
			if members != 0 {
				clock = testClock(dst.native.Members[0].JailUntil)
				seq := signerWithSource(t, t.TempDir(), 2, false, updated.Schedule)
				defer func() { _ = seq.Close() }()
				offers = []consensus.Offer{{Index: 0, Signer: seq, Input: protocol.Quote{BidGwei: 1}}}
			}
			v := signerWithSource(t, t.TempDir(), 1, true, updated.Schedule)
			defer func() { _ = v.Close() }()
			incoming, err := dst.ProduceBlock(t.Context(), &clock, v, Production{Offers: offers})
			if err != nil {
				t.Fatal(err)
			}
			if err := dst.Import(t.Context(), incoming); err != nil {
				t.Fatal(err)
			}
			check()
			head := dst.Head()
			if err := dst.Close(); err != nil {
				t.Fatal(err)
			}
			// An earlier self build is also valid on the original schedule.
			// Reinstating that schedule must expose the real signed conflict.
			if members == 0 {
				updated = *img
			}
			dst, err = OpenNode(dir, &updated)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dst.Close() }()
			if dst.Halted() || dst.Head() != head {
				t.Fatal("schedule mismatch persisted a safety halt or changed the head")
			}
			if members == 0 {
				v := signerWithSource(t, journal, 1, true, img.Schedule)
				defer func() { _ = v.Close() }()
				if err := dst.CheckSigningHistory(v); !errors.Is(err, consensus.ErrSafetyHalt) || !dst.Halted() {
					t.Fatal("lost signed conflict after restoring schedule", err)
				}
			}
		})
	}
}
