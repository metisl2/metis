package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

func upgradeSchedule(t *testing.T, start, two, three uint64) protocol.Schedule {
	t.Helper()
	rules := protocol.V1Rules()
	rules.Enrollment = protocol.NoNewBindings()
	rules.DAEnvelopeUnits++
	v3 := rules
	v3.AuthenticationVersion[0] ^= 1
	plan, err := protocol.NewSchedule(1, start, []protocol.ProtocolUpgrade{{Timestamp: two, Version: 2}, {Timestamp: three, Version: 3}},
		protocol.RuleTransition{From: 1, To: 2, Rules: rules}, protocol.RuleTransition{From: 2, To: 3, Rules: v3})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestInstalledScheduleExtension(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	initial := img.Commitments
	dir := t.TempDir()
	n := installed(t, dir, img)
	clock := testClock(n.Head().Time)
	transfer := workload(t, n).Transactions[:1]
	valDir, seqDir := t.TempDir(), t.TempDir()
	produce := func(want protocol.ProtocolVersion) protocol.Head {
		t.Helper()
		val := signerWithSource(t, valDir, 1, true, img.Schedule)
		seq := signerWithSource(t, seqDir, 2, false, img.Schedule)
		input := protocol.Quote{BidGwei: 1}
		if want == 2 {
			input.Transactions = transfer
		}
		raw, err := n.Produce(t.Context(), &clock, val, seq, input)
		if err = errors.Join(err, val.Close(), seq.Close()); err != nil {
			t.Fatal(err)
		}
		if err = n.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil || r.Open.ProtocolVersion != want || r.Header.ExecutionTime != n.CurrentHeader().Time || n.config.LatestFork(n.CurrentHeader().Time) != forks.Amsterdam {
			t.Fatalf("expected V%d execution: %v", want, err)
		}
		if want == 2 {
			receipt, err := n.ExecutionChain().TransactionReceipt(crypto.Keccak256Hash(transfer[0]))
			if err != nil || receipt == nil || receipt.DAGasUsed != 129 || receipt.DAGasPrice == 0 || receipt.DAFee.Uint64() != 129*receipt.DAGasPrice {
				t.Fatalf("activation transfer: %+v %v", receipt, err)
			}
		}
		head := n.Head()
		if err = n.Close(); err != nil {
			t.Fatal(err)
		}
		return head
	}
	before := produce(1)
	activation := before.Time + 10
	img.Schedule = upgradeSchedule(t, img.Execution.Timestamp, activation, activation+10)
	reopen := func(expected protocol.Head) {
		t.Helper()
		var err error
		n, err = OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		if n.Head() != expected || img.Commitments != initial {
			t.Fatal("schedule changed installed commitments")
		}
	}
	reopen(before)
	clock = testClock(activation)
	after := produce(2)
	reopen(after)
	checkScheduleHistory(t, n, valDir, before, after)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	// A different release must reject a backdated reinterpretation.
	img.Schedule = upgradeSchedule(t, img.Execution.Timestamp, img.Execution.Timestamp+1, activation)
	if bad, err := OpenNode(dir, img); err == nil {
		_ = bad.Close()
		t.Fatal("accepted reinterpretation of installed history")
	}
}

func TestValidatorUpdateReplay(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	m, err := genesis.ReadManifest(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range m.Sequencers {
		m.LiquidGwei += member.BondGwei + member.BidBalanceGwei
	}
	m.Sequencers = m.Sequencers[:0]
	rawManifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	if err = os.WriteFile(file, rawManifest, 0600); err != nil {
		t.Fatal(err)
	}
	img := testgenesis.FreshPackageFrom(t, file, dir, "../contracts/out")
	h, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	child, err := h.Successor(img.SourceAuthority(), img.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	n := installed(t, t.TempDir(), img)
	defer func() { _ = n.Close() }()
	if err = n.StageHistory(&h); err != nil {
		t.Fatal(err)
	}
	val := signerWithSource(t, t.TempDir(), 1, true, img.Schedule)
	defer func() { _ = val.Close() }()
	fixtureFor(val).source = archivedSource{Finalized: true, Canonical: true, ExecutionOptimistic: new(bool), ExecutionHash: child.Execution, ExecutionNumber: child.Number, BeaconRoot: child.Finality}
	clock := testClock(img.Execution.Timestamp)
	raw, err := n.ProduceBlock(t.Context(), &clock, val, Production{})
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	r, err := n.Records().InstalledNativeReplay(1)
	root, rootErr := img.AnchorRoot(child)
	if err != nil || rootErr != nil || !r.Public().Body().IsValidator() || n.source.parentRoot != root || root == img.GenesisAnchorRoot() {
		t.Fatal("missing Validator UPDATE", err)
	}
	for _, signed := range []bool{true, false} {
		replica := installed(t, t.TempDir(), img)
		defer func() { _ = replica.Close() }()
		if err := replica.StageReplayHistory(&h, new(r.Public())); err != nil {
			t.Fatal(err)
		}
		if signed {
			err = replica.Import(t.Context(), raw)
		} else {
			err = replica.ApplyAcceptedReplay(t.Context(), &r)
		}
		if err != nil || replica.Head() != n.Head() || replica.source.parentRoot != root {
			t.Fatal("UPDATE replay", signed, err)
		}
	}
}

func TestUpdateOnRetriedOpen(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, dir)
	start := img.Execution.Timestamp
	rules := protocol.V1Rules()
	rules.AuthenticationVersion[0] ^= 1
	plan, err := protocol.NewSchedule(1, start, []protocol.ProtocolUpgrade{{Timestamp: start + 5, Version: 2}},
		protocol.RuleTransition{From: 1, To: 2, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	img.Schedule = plan
	n := installed(t, t.TempDir(), img)
	defer func() { _ = n.Close() }()
	h, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = n.StageHistory(&h); err != nil {
		t.Fatal(err)
	}
	child, err := h.Successor(img.SourceAuthority(), img.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	confirmation := archivedSource{Finalized: true, Canonical: true, ExecutionOptimistic: new(bool), ExecutionHash: child.Execution, ExecutionNumber: child.Number, BeaconRoot: child.Finality}
	val := signerWithSource(t, t.TempDir(), 1, true, img.Schedule)
	seq := signerWithSource(t, t.TempDir(), 2, false, img.Schedule)
	defer func() { _ = val.Close(); _ = seq.Close() }()
	fixtureFor(val).source = confirmation
	fixtureFor(seq).source = confirmation
	clock := testClock(start)
	first, _, err := n.auction().SignOpen(t.Context(), &clock, val, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = val.CloseAttempt(1, 1); !errors.Is(err, rolesigner.ErrAttemptClosed) {
		t.Fatal(err)
	}
	clock = testClock(start + 10)
	replaced := first
	replaced.Attempt++
	replaced.Parent.ConsensusRoot[0]++
	if _, err := val.SignOpen(t.Context(), &replaced, nil); !errors.Is(err, storage.ErrConflictingSigningIntent) {
		t.Fatal("retry signed on a different parent", err)
	}
	retry, _, err := n.auction().SignOpen(t.Context(), &clock, val, 2)
	if err != nil || first.ProtocolVersion != 1 || retry.ProtocolVersion != 2 || first.Parent != retry.Parent || retry.PublicationPlan == first.PublicationPlan {
		t.Fatal("stale authentication on retry", err)
	}
	changed := retry
	changed.PublicationPlan = first.PublicationPlan
	if _, err = n.round().ValidateOpen(changed); err == nil {
		t.Fatal("accepted stale source authentication")
	}
	replica := installed(t, t.TempDir(), img)
	reader := sequencerSigner(t, t.TempDir(), 3)
	defer func() { _ = replica.Close(); _ = reader.Close() }()
	produce := func(expected l1source.Anchor) {
		t.Helper()
		nonce := n.head.E
		tx := originReader(t, n, reader, nonce)
		raw, err := n.Produce(t.Context(), &clock, val, seq, protocol.Quote{BidGwei: 1, Transactions: [][]byte{tx}})
		if err != nil {
			t.Fatal(err)
		}
		if err = n.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		bundle, err := n.History().ExportBundle(n.head.H)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = replica.ReplayBundle(t.Context(), bundle, nil, nil); err != nil || replica.Head() != n.Head() {
			t.Fatal("independent UPDATE replay", err)
		}
		checkOriginReader(t, replica, reader, nonce, expected)
		if n.Head().H == 1 {
			record, err := protocol.DecodeRecord(raw)
			if err != nil {
				t.Fatal(err)
			}
			input, err := record.NativeReplay()
			if err != nil {
				t.Fatal(err)
			}
			for _, signed := range []bool{true, false} {
				offline := installed(t, t.TempDir(), img)
				defer func() { _ = offline.Close() }()
				if err := offline.StageReplayHistory(&h, new(input.Public())); err != nil {
					t.Fatal(err)
				}
				if signed {
					err = offline.Import(t.Context(), raw)
				} else {
					err = offline.ApplyAcceptedReplay(t.Context(), &input)
				}
				if err != nil || offline.Head() != n.Head() || offline.SourceStatus() != n.SourceStatus() {
					t.Fatalf("offline UPDATE signed=%v: %v", signed, err)
				}
			}
		}
	}
	produce(img.Anchor())
	if n.source.parentRoot != retry.PublicationPlan || n.source.applied != img.GenesisAnchorRoot() || n.source.parent.AuthenticationVersion != common.Hash(rules.AuthenticationVersion) {
		t.Fatal("wrong published/applied projection")
	}
	// Restore a checkpoint while Published and Applied are different.
	signed, err := n.Records().SignedHeaderAt(n.head.H)
	if err != nil {
		t.Fatal(err)
	}
	snap := chainsnapshot.Base{Header: signed.Header}
	if err = snap.CaptureNative(*n.native); err != nil {
		t.Fatal(err)
	}
	if err = collectSnapshotSources(&snap, n.History(), n.head.H, nil); err != nil {
		t.Fatal(err)
	}
	base, err := replica.authenticateSnapshot(&snap, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{StateAnchor: replica.Head().Anchor(protocol.OutboxCheckpoint{})}, false)
	if err != nil || base.Source.applied != img.GenesisAnchorRoot() || base.Source.parentRoot != retry.PublicationPlan {
		t.Fatal("snapshot lost historical authentication", err)
	}
	replica.useBase(base)
	child.AuthenticationVersion = common.Hash(rules.AuthenticationVersion)
	produce(child)
	if n.source.applied != retry.PublicationPlan || n.source.parentRoot != retry.PublicationPlan {
		t.Fatal("inheritance changed source")
	}
	if err = n.StageHistory(&h); !errors.Is(err, l1source.ErrNotSuccessor) {
		t.Fatal("same-height UPDATE", err)
	}
}

func TestSignedScheduleConflict(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	parent := img.Execution.ToBlock().Header()
	parent.Time = 990
	head := protocol.Head{Time: 995, ExecutionHash: parent.Hash(), ExecutionRoot: parent.Root, ConsensusRoot: img.Commitments.ConsensusStateRoot, BlockID: img.Commitments.GenesisBlockID}
	for _, stamp := range []uint64{997, 999, 1000} {
		dir := t.TempDir()
		old, _ := protocol.NewSchedule(1, 990, nil)
		v := signerWithSource(t, dir, 1, true, old)
		role := v.Key().Record(protocol.NetworkInstanceID(img.NetworkInstanceID()))
		img.Schedule = old
		o, err := consensus.Open(head, role, img, parent, img.GenesisAnchorRoot(), stamp, 1, protocol.MinCandidateBytes)
		if err != nil || o.ExecutionTime != stamp || o.ProtocolVersion != 1 {
			t.Fatal("wrong first Open", err)
		}
		sig, err := v.SignOpen(t.Context(), &o, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = v.Close(); err != nil {
			t.Fatal(err)
		}
		plan := upgradeSchedule(t, 990, 1000, 1100)
		v = signerWithSource(t, dir, 1, true, plan)
		duty, err := v.AuctionDuty(1, 1)
		if stamp < 1000 {
			if err != nil || duty.Open == nil || *duty.Open != o {
				t.Fatal("lost pre-upgrade duty", err)
			}
			restored, err := v.SignOpen(t.Context(), &o, nil)
			if err != nil || !bytes.Equal(sig, restored) {
				t.Fatal("re-signed stored intent", err)
			}
			if stamp == 997 {
				if err := v.CloseAttempt(1, 1); !errors.Is(err, rolesigner.ErrAttemptClosed) {
					t.Fatal(err)
				}
				img.Schedule = plan
				o, err = consensus.Open(head, role, img, parent, img.GenesisAnchorRoot(), 1001, 2, protocol.MinCandidateBytes)
				if err != nil || o.ExecutionTime != 1001 || o.ProtocolVersion != 2 {
					t.Fatal("wrong retry Open", err)
				}
				retry, err := v.SignOpen(t.Context(), &o, nil)
				if err != nil || protocol.VerifySignature(plan.Rules(2).Signing, protocol.OpenSigning, &o, retry, v.Key()) != nil {
					t.Fatal("missing valid V2 retry after closing V1", err)
				}
			}
		} else {
			if !errors.Is(err, storage.ErrConflictingSigningIntent) {
				t.Fatal("missing schedule conflict", err)
			}
			if err := v.CloseAttempt(1, 1); !errors.Is(err, storage.ErrConflictingSigningIntent) {
				t.Fatal("closed an incompatible old intent", err)
			}
			retry := o
			retry.ProtocolVersion = 2
			if _, err := v.SignOpen(t.Context(), &retry, nil); !errors.Is(err, storage.ErrConflictingSigningIntent) {
				t.Fatal("overwritten conflicting intent", err)
			}
			original, _, err := v.Intent(1, protocol.OpenSigning, 1)
			expected, _ := protocol.MarshalSSZ(&o)
			if err != nil || !bytes.Equal(original, expected) {
				t.Fatal("lost original intent", err)
			}
		}
		if err = v.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A safe close permits retry while preserving the original Open as evidence.
func TestClosedOpenScheduleRecovery(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	activation := start + 10
	upgraded := *img
	upgraded.Schedule = upgradeSchedule(t, start, activation, activation+100)
	n := installed(t, t.TempDir(), &upgraded)
	defer func() { _ = n.Close() }()
	parent := n.Head()
	header, key, limit := n.CurrentHeader(), n.native.ValidatorKey, n.native.Execution.MaxCandidateBytes
	plan, err := n.PublicPlan(n.source.parentRoot)
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(t *testing.T, interrupted bool, times ...uint64) (string, protocol.Open, protocol.NativeSignature) {
		t.Helper()
		dir := t.TempDir()
		v := validatorSigner(t, dir, 1)
		defer func() { _ = v.Close() }()
		var o protocol.Open
		var sig protocol.NativeSignature
		var err error
		for i, stamp := range times {
			o, err = consensus.Open(parent, key, img, header, img.GenesisAnchorRoot(), stamp, uint64(i+1), limit)
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if interrupted && i == len(times)-1 {
				cancelled, cancel := context.WithCancel(ctx)
				v.OnSigningStage = func(_ protocol.SigningPurpose, stage string) {
					if stage == "intent" {
						cancel()
					}
				}
				sig, err = v.SignOpen(cancelled, &o, plan)
				cancel()
				if !errors.Is(err, context.Canceled) || sig != nil {
					t.Fatal("expected interrupted Open reservation", err)
				}
			} else if sig, err = v.SignOpen(ctx, &o, plan); err != nil {
				t.Fatal(err)
			}
			if o.Attempt == 3 {
				break
			}
			if err := v.CloseAttempt(1, o.Attempt); !errors.Is(err, rolesigner.ErrAttemptClosed) {
				t.Fatal(err)
			}
		}
		return dir, o, sig
	}
	// Produce a valid A3 on the same parent with a compatible journal.
	dir, _, _ := prepare(t, false, start+1, activation-1)
	v := signerWithSource(t, dir, 1, true, upgraded.Schedule)
	s := signerWithSource(t, t.TempDir(), 2, false, upgraded.Schedule)
	defer func() { _ = v.Close(); _ = s.Close() }()
	clock := testClock(activation + 5)
	raw, err := n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	r, err := n.signingReplay(1)
	production, _ := r.Public().Body().Auction()
	if err != nil || production.Open.Attempt != 3 || production.Open.ProtocolVersion != 2 {
		t.Fatal("compatible V2 retry", err)
	}
	a := rolesigner.SigningRetirement{NetworkInstanceID: production.Open.NetworkInstanceID, KeyID: common.Hash(production.Open.ValidatorKeyID), Through: 1, LastBlockID: n.Head().BlockID, AcceptedID: common.Hash{1}}
	retire := func(operator *rolesigner.Signer) error {
		return operator.ReconcileBatch(1, a, n.signingReplay, func(rolesigner.SigningRetirement) error { return nil }, func() error { return nil })
	}
	if err := retire(v); err != nil || v.RetiredThrough() != 1 {
		t.Fatal("compatible retirement", err)
	}
	for _, tc := range []struct {
		name        string
		times       []uint64
		interrupted bool
	}{
		{"closed signed", []uint64{start + 1, activation}, false},
		{"closed reserved", []uint64{start + 1, activation}, true},
		{"active signed", []uint64{start + 1, activation - 1, activation + 5}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, original, sig := prepare(t, tc.interrupted, tc.times...)
			v := signerWithSource(t, dir, 1, true, upgraded.Schedule)
			v.OnSigningStage = func(p protocol.SigningPurpose, step string) { t.Errorf("unexpected %s %s", p, step) }
			conflict := func(err error) {
				t.Helper()
				detail := fmt.Sprintf("network %x H=1 Attempt=%d T_exec=%d signed V1 scheduled V2", original.NetworkInstanceID, original.Attempt, original.ExecutionTime)
				if !errors.Is(err, storage.ErrConflictingSigningIntent) || !strings.Contains(err.Error(), detail) {
					t.Errorf("missing original Open conflict: %v", err)
				}
			}
			_, err := v.AuctionDuty(1, 3)
			conflict(err)
			_, err = v.SignOpen(t.Context(), &production.Open, plan)
			conflict(err)
			conflict(v.CloseAttempt(1, 3))
			conflict(v.CheckHistory(parent, nil, nil, nil))
			conflict(n.CheckSigningHistory(v))
			conflict(retire(v))
			if v.RetiredThrough() != 0 {
				t.Error("retired conflicting duties")
			}
			want, err := protocol.MarshalSSZ(&original)
			if err != nil {
				t.Fatal(err)
			}
			body, saved, err := v.Intent(1, protocol.OpenSigning, original.Attempt)
			if err != nil || !bytes.Equal(body, want) || !bytes.Equal(saved, plan) {
				t.Fatal("lost original Open or plan", err)
			}
			if body, _, err := v.Intent(1, protocol.OpenSigning, 3); err != nil || original.Attempt < 3 && body != nil {
				t.Error("reserved A3 after conflict", err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			stored, err := storage.NewSigningSlot(protocol.OpenSigning, 1, original.Attempt).ReadSignature(db)
			if err != nil || (stored == nil) != tc.interrupted || stored != nil && !bytes.Equal(*stored, sig) {
				t.Fatal("changed original signing response", err)
			}
		})
	}
}

func TestScheduledExecutionIntervals(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	plan := meterSchedule(t, start, start+1)
	release := installTestFork(t, img, plan.Upgrades(), escrowForkRules(plan.Rules(2)))
	f := newRequestNodes(t, img)
	parent := f.n.Head()
	escrow := f.n.frozen.Escrow
	beforeFork := f.el()
	storageRoot, nonce, balance := beforeFork.GetStorageRoot(escrow), beforeFork.GetNonce(escrow), *beforeFork.GetBalance(escrow)
	if beforeFork.GetCodeHash(escrow) != protocol.V1Rules().DepositEscrowCodeHash || beforeFork.Error() != nil {
		t.Fatal("missing V1 Escrow", beforeFork.Error())
	}
	// The actual parent timestamp forces a V2 prebuild while T_open is still V1.
	tx := f.tx(3, fixtureAddress(f.other), 1, "")
	price := f.n.daPrice()
	vault := f.n.frozen.OperationsVault
	before := f.el().GetBalance(vault).Uint64()
	f.normal(tx)
	receipt, err := f.n.ExecutionChain().TransactionReceipt(crypto.Keccak256Hash(tx))
	paid := f.el().GetBalance(vault).Uint64() - before
	if err != nil || receipt == nil || receipt.DAGasUsed != 129 || receipt.DAGasPrice != price || receipt.DAFee.Uint64() != paid || paid != 129*price {
		t.Fatalf("prebuild DA payment %d, receipt %+v: %v", paid, receipt, err)
	}
	r, err := protocol.DecodeRecord(f.steps[0].Record)
	if err != nil || r.Open.OpenTime != start || r.Open.ExecutionTime != start+1 || r.Open.ProtocolVersion != 2 {
		t.Fatal("prebuild did not cross activation", err)
	}
	record, witness, err := f.n.Export(1)
	if err != nil {
		t.Fatal(err)
	}
	bundle := storage.ReplayBundle{Record: record, Witness: witness}
	replay := func() *Node {
		n := installed(t, t.TempDir(), img)
		t.Cleanup(func() { _ = n.Close() })
		return n
	}
	a, b := replay(), replay()
	origin, err := a.ReplayOriginTransition(t.Context(), bundle)
	if err != nil {
		t.Fatal(err)
	}
	// Rebuild the pre-Origin root from Genesis without the upgrade dispatcher.
	// This first NORMAL has no penalty or parent projection.
	header := f.n.CurrentHeader()
	chain := b.History()
	beforeFork, err = chain.openExecutionState(parent.ExecutionRoot)
	if err != nil {
		t.Fatal(err)
	}
	evm := vm.NewEVM(core.NewEVMBlockContext(header, chain, &header.Coinbase), beforeFork, chain.Config(), vm.Config{})
	defer evm.Release()
	beforeFork.SetCode(escrow, release[0].escrow, tracing.CodeChangeUnspecified)
	beforeFork.Finalise(evm.GetRules())
	core.PreExecution(t.Context(), header.ParentBeaconRoot, chain.GetHeader(header.ParentHash, parent.E), chain.Config(), evm, header.Number, header.Time)
	wantPre := beforeFork.IntermediateRoot(evm.GetRules())
	if beforeFork.Error() != nil || wantPre == parent.ExecutionRoot || origin.Public.PreRoot != wantPre ||
		len(origin.Public.Projection) != 0 || origin.Public.PostRoot != wantPre {
		t.Fatalf("parent %s, want pre-Origin %s, got %s -> %s: %v", parent.ExecutionRoot, wantPre, origin.Public.PreRoot, origin.Public.PostRoot, beforeFork.Error())
	}
	prefix, err := f.n.InstalledView().TransactionPrefixWitness(t.Context(), header, 1)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := b.ReplayQueueTransition(t.Context(), bundle)
	if err != nil {
		t.Fatal(err)
	}
	f.captureAccessList()
	checkPredeployCodeChanges(t, f.steps[0].AccessList, map[common.Address]common.Hash{escrow: img.Schedule.Rules(2).DepositEscrowCodeHash})
	afterFork := f.el()
	if afterFork.GetCodeHash(escrow) != img.Schedule.Rules(2).DepositEscrowCodeHash || afterFork.GetCodeHash(f.n.frozen.Hub) != protocol.V1Rules().HubCodeHash {
		t.Fatal("wrong predeploy code after Escrow replacement", afterFork.Error())
	}
	if afterFork.GetStorageRoot(escrow) != storageRoot || afterFork.GetNonce(escrow) != nonce || *afterFork.GetBalance(escrow) != balance || afterFork.Error() != nil {
		t.Fatalf("Escrow storage %s -> %s nonce %d -> %d balance %v -> %v: %v", storageRoot, afterFork.GetStorageRoot(escrow), nonce, afterFork.GetNonce(escrow), &balance, afterFork.GetBalance(escrow), afterFork.Error())
	}
	if origin.Public.ProtocolVersion != 2 || prefix.Public.ProtocolVersion != 2 || queue.ProtocolVersion != 2 ||
		origin.Public.PostRoot != prefix.Public.PreRoot || prefix.Public.PostRoot != queue.PreRoot || queue.PostRoot != f.n.Head().ExecutionRoot ||
		a.Head() != f.n.Head() || b.Head() != f.n.Head() || parent.ExecutionRoot == f.n.Head().ExecutionRoot {
		t.Fatalf("disconnected intervals: origin %s tx %s -> %s queue %s -> %s final %s", origin.Public.PostRoot, prefix.Public.PreRoot, prefix.Public.PostRoot, queue.PreRoot, queue.PostRoot, f.n.Head().ExecutionRoot)
	}
}

func TestFutureEstimateAndLateRecord(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	plan, err := protocol.NewSchedule(1, start, []protocol.ProtocolUpgrade{{Timestamp: start + 2, Version: 2}})
	if err != nil {
		t.Fatal(err)
	}
	img.Schedule = plan
	f := newRequestNodes(t, img)
	before, err := f.n.InstalledView().DAFeeConfig(0)
	if err != nil || !before.Predicted || before.PredictionError == "" || before.ProtocolVersion != 2 || before.PriceWei != nil {
		t.Fatalf("wrong unavailable prediction: %+v %v", before, err)
	}
	f.normal()
	view := f.n.InstalledView()
	past, err := view.DAFeeConfig(0)
	if err != nil || past.Predicted || past.ProtocolVersion != 1 || past.ExecutionTime != start+1 || past.PriceWei == nil || *past.PriceWei == 0 {
		t.Fatal("forecast used for delayed record", err)
	}
	actual, err := view.DAFeeConfig(1)
	if err != nil || actual.Charged == nil || actual.Charged.Predicted || actual.Charged.ExecutionTime != start+1 || actual.Charged.PriceWei == nil || *actual.Charged.PriceWei != *past.PriceWei || actual.PredictionError == "" || actual.Source.Head != f.n.Head() {
		t.Fatal("failed estimate hid verified historical charge", err)
	}
	if _, err := view.EstimateBuild(f.n.CurrentHeader(), actual.Source.AnchorRoot, start+2); err == nil {
		t.Fatal("unsupported estimate")
	}
}
