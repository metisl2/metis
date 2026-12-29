package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/state"
)

func forkRuntime(t *testing.T, name string) []byte {
	t.Helper()
	a, err := jsonfile.Read[struct {
		DeployedBytecode struct{ Object hexutil.Bytes }
	}]("../contracts/out/HubFork.sol/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return a.DeployedBytecode.Object
}

func escrowForkRules(rules protocol.VersionRules) protocol.VersionRules {
	rules.DepositEscrowCodeHash = common.HexToHash("0x694a9437003cd84b9cdae1750edcd3104bc9f558acbd8751833129a355a76b12")
	return rules
}

func hubForkRules(name string, rules protocol.VersionRules) protocol.VersionRules {
	hash := map[string]string{
		"V2": "0xf57a1b4c1740f4689565d93d6cdfdd7d7b03489bb6f41c4be96b9ec6ddbab1a0",
		"V3": "0xf657893a43de3e5fea8fb765680cbc916b05d6ba5e13f6c8b28e64ae0e5a23fa",
	}
	rules.HubCodeHash = common.HexToHash(hash[name])
	return rules
}

// Test-only steps for V2 and V3. Only this release migrates every Hub replacement.
type forkRelease [2]forkStep

type forkStep struct {
	hub, escrow []byte
	migrate     [4]byte
}

func (r forkRelease) Check(old protocol.VersionRules, transition protocol.RuleTransition) (bool, error) {
	to, next := transition.To, transition.Rules
	if to != transition.From+1 || (to != 2 && to != 3) {
		return false, errors.New("wrong test fork predecessor")
	}
	step := r[to-2]
	if step.hub == nil && step.escrow == nil {
		return false, nil
	}
	if !matchesForkCode(step.escrow, old.DepositEscrowCodeHash, next.DepositEscrowCodeHash) {
		return false, errors.New("wrong Escrow runtime")
	}
	if !matchesForkCode(step.hub, old.HubCodeHash, next.HubCodeHash) {
		return false, errors.New("wrong Hub runtime")
	}
	if step.hub != nil && step.migrate == ([4]byte{}) {
		return false, fmt.Errorf("missing V%d migration", to)
	}
	return true, nil
}

func matchesForkCode(code []byte, old, next common.Hash) bool {
	if old == next {
		return code == nil
	}
	return crypto.Keccak256Hash(code) == next
}

func (r forkRelease) Apply(to protocol.ProtocolVersion, s *execution.PredeployState) error {
	step := r[to-2]
	// V3 reads the new Escrow interface during its Hub migration.
	if step.escrow != nil {
		s.ReplaceCode(genesis.DepositEscrowAddress(), step.escrow)
	}
	if step.hub == nil {
		return nil
	}
	hub := protocol.RequestHubAddress()
	s.ReplaceCode(hub, step.hub)
	out, err := s.SystemCall(hub, step.migrate[:])
	if err != nil {
		return err
	}
	if len(out) != 0 {
		return errors.New("unexpected Hub migration output")
	}
	return nil
}

// Simulate an implementation that validates the intended release but omits the V3 call.
type skipV3Migration struct{ forkRelease }

func (r skipV3Migration) Apply(to protocol.ProtocolVersion, s *execution.PredeployState) error {
	if to != 3 {
		return r.forkRelease.Apply(to, s)
	}
	s.ReplaceCode(genesis.DepositEscrowAddress(), r.forkRelease[1].escrow)
	s.ReplaceCode(protocol.RequestHubAddress(), r.forkRelease[1].hub)
	return nil
}

func installTestFork(t *testing.T, img *genesis.Image, upgrades []protocol.ProtocolUpgrade, rules ...protocol.VersionRules) forkRelease {
	t.Helper()
	var transitions []protocol.RuleTransition
	var release forkRelease
	previous := protocol.V1Rules()
	for i, r := range rules {
		version := upgrades[i].Version
		transitions = append(transitions, protocol.RuleTransition{From: version - 1, To: version, Rules: r})
		if r.HubCodeHash != previous.HubCodeHash {
			release[i].hub = forkRuntime(t, fmt.Sprintf("HubForkV%d", version))
			release[i].migrate = abimethod.Selector(fmt.Sprintf("migrateV%d()", version))
		}
		if r.DepositEscrowCodeHash != previous.DepositEscrowCodeHash {
			release[i].escrow = forkRuntime(t, "EscrowFork")
		}
		previous = r
	}
	plan, err := protocol.NewSchedule(1, img.Execution.Timestamp, upgrades, transitions...)
	if err != nil {
		t.Fatal(err)
	}
	img.Release = execution.Release{Schedule: plan, Predeploys: release}
	return release
}

// Amsterdam coalesces all replacements at index zero per address.
func checkPredeployCodeChanges(t *testing.T, raw []byte, expected map[common.Address]common.Hash) {
	t.Helper()
	var list bal.BlockAccessList
	if err := rlp.DecodeBytes(raw, &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if len(a.CodeChanges) == 0 {
			continue
		}
		if len(a.CodeChanges) != 1 || a.CodeChanges[0].BlockAccessIndex != 0 || crypto.Keccak256Hash(a.CodeChanges[0].NewCode) != expected[a.Address] {
			t.Fatal("unexpected BAL code change", a.Address)
		}
		delete(expected, a.Address)
	}
	if len(expected) != 0 {
		t.Fatal("missing BAL code change", expected)
	}
}

// The anchor is the independently imported local head. L1 acceptance is
// outside this test. Restore the native and EL view with both forks due.
func restoreForkBase(t *testing.T, n *Node) {
	t.Helper()
	head := n.Head()
	signed, err := n.Records().SignedHeaderAt(head.H)
	if err != nil {
		t.Fatal(err)
	}
	snap := chainsnapshot.Base{Header: signed.Header}
	if err = snap.CaptureNative(*n.native); err != nil {
		t.Fatal(err)
	}
	if err = collectSnapshotSources(&snap, n.History(), head.H, nil); err != nil {
		t.Fatal(err)
	}
	base, err := n.authenticateSnapshot(&snap, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{StateAnchor: head.Anchor(protocol.OutboxCheckpoint{})}, false)
	if err != nil {
		t.Fatal(err)
	}
	n.useBase(base)
	n.historyBase = base
	if err := n.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
}

func TestValidatorDeferredPredeployFork(t *testing.T) {
	t.Parallel()
	img, _ := auctionGenesis(t, 1)
	start := img.Execution.Timestamp
	installTestFork(t, img, []protocol.ProtocolUpgrade{{Timestamp: start + 1, Version: 2}, {Timestamp: start + 2, Version: 3}},
		hubForkRules("V2", protocol.V1Rules()), escrowForkRules(hubForkRules("V3", protocol.V1Rules())))
	f := newRequestNodes(t, img)
	f.clock = testClock(start + 2)
	f.outcome(protocol.NoReveal, 0, f.seq)
	if f.n.head.E != 0 || f.el().GetCodeHash(f.n.frozen.Hub) != protocol.V1Rules().HubCodeHash {
		t.Fatal("CL-only activated the EL upgrade")
	}
	r := f.selfBuild()
	if r.BuildContext().ProtocolVersion != 3 || f.n.head.E != 1 {
		t.Fatal("wrong activation height")
	}
	f.captureAccessList()
	rules := img.Schedule.Rules(3)
	checkPredeployCodeChanges(t, f.steps[1].AccessList, map[common.Address]common.Hash{f.n.frozen.Hub: rules.HubCodeHash, f.n.frozen.Escrow: rules.DepositEscrowCodeHash})
}

func TestPredeployForkHistory(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	release := installTestFork(t, img, []protocol.ProtocolUpgrade{{Timestamp: start + 10, Version: 2}, {Timestamp: start + 25, Version: 3}},
		hubForkRules("V2", protocol.V1Rules()), escrowForkRules(hubForkRules("V3", protocol.V1Rules())))
	schedule := img.Schedule
	f := newRequestNodes(t, img)
	hub, escrow := f.n.frozen.Hub, f.n.frozen.Escrow
	txs := f.creationTransactions(1, 1000)
	f.normal(append(txs, f.fundRewards(31, 1, 100_000_000)...)...)
	f.captureAccessList()
	parent := f.n.Head()
	pending, err := f.n.native.PendingKeyRequest(1)
	if err != nil {
		t.Fatal(err)
	}
	var backlog [protocol.MaxRequestPrefix]protocol.HubRequest
	db := f.el()
	for i := range backlog {
		backlog[i], err = execution.ReadQueuedRequest(db, hub, 17+uint64(i), schedule)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []protocol.ProtocolVersion{2, 3} {
		f.clock += 12
		f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}, Deliver: func(ctx context.Context, s protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, s.Selection.RevealDeadline)
		}})
		head := f.n.Head()
		record, err := protocol.DecodeRecord(f.steps[head.H-1].Record)
		if err != nil || record.Open.ProtocolVersion != version || schedule.VersionAt(record.Open.ExecutionTime) != version || head.ExecutionHash != parent.ExecutionHash || head.ExecutionRoot != parent.ExecutionRoot || head.E != 1 {
			t.Fatalf("V%d CL-only moved EL or missed fork: %v", version, err)
		}
	}
	restoreForkBase(t, f.replica)
	reveal := f.creationReveals(1, 1)
	if ok, err := f.admitKeyReveal(reveal[0]); !ok || err != nil || len(f.n.preferredKeyReveals(schedule.Rules(3).Enrollment)) != 1 {
		t.Fatal("pending reveal lost before deferred Escrow replacement", err)
	}
	before := f.n.Head()
	f.checkDiscardedFork(release)
	if f.n.Head() != before {
		t.Fatal("discarded candidate advanced installed head")
	}
	installed, err := f.n.openExecutionState(before.ExecutionRoot)
	if err != nil {
		t.Fatal(err)
	}
	if installed.GetCodeHash(hub) != protocol.V1Rules().HubCodeHash || installed.GetCodeHash(escrow) != protocol.V1Rules().DepositEscrowCodeHash || installed.GetBalance(escrow).Uint64() != 1016*params.GWei || f.n.native.ConsumedSequence != 16 {
		t.Fatalf("pre-fork state: escrow %v consumed %d", installed.GetBalance(escrow), f.n.native.ConsumedSequence)
	}

	source, frozen := f.n.source, f.n.frozen
	f.normal()
	f.captureAccessList()
	// Both CodeHashes are correct even if the V3 migration is omitted.
	// Replaying the same signed H4 Witness must still reject that execution.
	record, err := protocol.DecodeSignedRecord(f.steps[3].Record)
	if err != nil {
		t.Fatal(err)
	}
	frozen.Predeploys = skipV3Migration{release}
	if _, err := f.n.replayWitness(t.Context(), &record, f.steps[3].Witness, before, source, frozen, source.parent); err == nil || err.Error() != "signed candidate violates registered predicate" {
		t.Fatal("expected signed execution mismatch without V3 migration", err)
	}
	checkPredeployCodeChanges(t, f.steps[3].AccessList, map[common.Address]common.Hash{hub: schedule.Rules(3).HubCodeHash, escrow: schedule.Rules(3).DepositEscrowCodeHash})
	recovered := f.interruptInstall(img, nil)
	values, err := f.hub.Methods["dequeue"].Outputs.Unpack(f.steps[3].Requests[0][1:])
	if err != nil {
		t.Fatal(err)
	}
	exported := values[0].([][]byte)
	if len(exported) != 16 {
		t.Fatal("expected full inherited prefix")
	}
	for i, queued := range backlog {
		item, err := queued.Encode()
		r := requestAt(t, f.n.native, queued.Sequence)
		if err != nil || !bytes.Equal(exported[i], item[:]) || r.Status != state.Accepted || r.ID != queued.ID(hub) {
			t.Fatal("incorrect inherited request", queued.Sequence, err)
		}
	}
	f.normal()
	f.captureAccessList()
	checkPredeployCodeChanges(t, f.steps[4].AccessList, nil)
	if err = recovered.Import(t.Context(), f.steps[4].Record); err != nil || recovered.Head() != f.n.Head() {
		t.Fatal("restarted history", err)
	}
	db = f.el()
	after, err := f.n.native.PendingKeyRequest(1)
	if err != nil || after != pending || db.GetBalance(escrow).Uint64() != 1000*params.GWei || f.n.native.ConsumedSequence != 32 || db.GetCodeHash(hub) != schedule.Rules(3).HubCodeHash || db.GetCodeHash(escrow) != schedule.Rules(3).DepositEscrowCodeHash {
		t.Fatal("lost pending deposit or repeated settlement", err)
	}
	client := f.rpcClient()
	for i, phase := range []string{"queued", "consumed"} {
		h := hexutil.Uint64(3 + i)
		var queue metisrpc.RequestQueue
		if err := client.CallContext(t.Context(), &queue, "metis_getRequestQueue", h); err != nil || queue.Allocated != 32 || queue.Exported != hexutil.Uint64(16*(i+1)) || queue.Consumed != queue.Exported {
			t.Fatal("historical Hub cursors", h, err)
		}
		var req metisrpc.Request
		if err := client.CallContext(t.Context(), &req, "metis_getRequest", hexutil.Uint64(17), h); err != nil || req.Phase != phase || req.ID != backlog[0].ID(hub) {
			t.Fatal("historical Hub request", h, err)
		}
	}
	f.replayPredeployFork()
	data, err := json.Marshal(struct {
		Upgrades      []protocol.ProtocolUpgrade
		HubRuntimes   []hexutil.Bytes
		EscrowRuntime hexutil.Bytes
		Steps         []requestStep
	}{schedule.Upgrades(), []hexutil.Bytes{release[0].hub, release[1].hub}, release[1].escrow, f.steps})
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_PREDEPLOY_FORK_EXPORT", "", "predeploy-fork.json", data)
	if len(f.n.preferredKeyReveals(schedule.Rules(3).Enrollment)) != 1 {
		t.Fatal("pending reveal lost after Escrow replacement")
	}
	f.withReveals(reveal)
	if requestAt(t, f.n.native, 1).Status != state.Accepted || !f.el().GetBalance(escrow).IsZero() {
		t.Fatal("inherited key failed to settle")
	}
}

func (f *requestHistory) checkDiscardedFork(release forkRelease) {
	t := f.t
	t.Helper()
	n := f.n
	hub := n.frozen.Hub
	var calls []execution.SystemCall
	n.frozen.TraceSystemCall = func(call execution.SystemCall) { calls = append(calls, call) }
	defer func() { n.frozen.TraceSystemCall = nil }()
	open, err := n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	// The second call must revert after the V2 write and V3 Escrow swap.
	release[1].migrate = release[0].migrate
	broken := n.round()
	broken.Frozen.Predeploys = release
	input := protocol.Quote{BidGwei: 1}
	if _, err = broken.PreExecuteNormal(t.Context(), &open, 0, &input); err == nil || !strings.Contains(err.Error(), "predeploy transition to V3") {
		t.Fatal("expected failed second migration", err)
	}
	calls = nil
	tr, err := n.PreExecuteNormal(t.Context(), &open, 0, &input)
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"migrateV2()", "migrateV3()"} {
		if len(calls) <= i || calls[i].To != hub || !bytes.Equal(calls[i].Input, crypto.Keccak256([]byte(name))[:4]) || calls[i].ExecutionGas == 0 || calls[i].ExecutionGas > 100_000 || calls[i].StateGas <= 0 || calls[i].StateGas > 100_000 {
			t.Fatalf("missing or unbounded %s", name)
		}
		t.Logf("%s execution=%d state=%d", name, calls[i].ExecutionGas, calls[i].StateGas)
	}
	db := candidateState(t, n, tr.Execution)
	first := common.Hash{31: 33}
	inherited := crypto.Keccak256Hash(n.image.NetworkInstanceID().Bytes(), common.Hash{31: 16}.Bytes(), first[:], common.BigToHash(big.NewInt(1016*params.GWei)).Bytes())
	if db.GetCodeHash(hub) != n.image.Schedule.Rules(3).HubCodeHash || db.GetState(hub, common.Hash{31: 9}) != first || db.GetState(hub, common.Hash{31: 10}) != inherited {
		t.Fatal("candidate did not migrate old cursors in order")
	}
}

func (f *requestHistory) replayPredeployFork() {
	t := f.t
	t.Helper()
	img := f.n.image
	n := installed(t, t.TempDir(), img)
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	var raw [][]byte
	for _, step := range f.steps {
		raw = append(raw, step.Record)
	}
	for i := range 2 {
		if _, _, err := da.BuildBatch(raw[i:i+2], img.Schedule, img.GenesisAnchorRoot(), nil); err == nil {
			t.Fatal("mixed DA versions", i)
		}
	}
	for _, records := range [][][]byte{raw[:1], raw[1:2], raw[2:]} {
		manifest, blobs, err := da.BuildBatch(records, img.Schedule, img.GenesisAnchorRoot(), nil)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := da.RecoverBatch(manifest, blobs, img.Schedule, img.GenesisAnchorRoot())
		if err != nil {
			t.Fatal(err)
		}
		for i := range inputs {
			full, e := inputs[i].OpenNative(nil)
			if e != nil {
				t.Fatal(e)
			}
			if err = n.ApplyAcceptedReplay(t.Context(), &full); err != nil {
				t.Fatal(err)
			}
			want, err := f.n.Records().InstalledHeadAt(n.Head().H)
			if err != nil || want != n.Head() {
				t.Fatal("unsigned replay diverged", err)
			}
		}
	}
	if n.Head() != f.n.Head() {
		t.Fatal("incomplete unsigned replay")
	}
}

func TestPredeployForkRelease(t *testing.T) {
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	upgrades := []protocol.ProtocolUpgrade{{Timestamp: start + 10, Version: 2}, {Timestamp: start + 25, Version: 3}}
	v2 := hubForkRules("V2", protocol.V1Rules())
	v3 := escrowForkRules(hubForkRules("V3", protocol.V1Rules()))
	release := installTestFork(t, img, upgrades, v2, v3)
	plan := img.Release
	check := func(release forkRelease, want string) {
		t.Helper()
		plan.Predeploys = release
		steps, err := plan.ExecutionUpgrades(img.Execution.Config, &types.Header{Time: start}, start+25)
		if err == nil || !strings.Contains(err.Error(), want) || len(steps) != 0 {
			t.Fatalf("expected %q before any step, got %v", want, err)
		}
	}
	for _, tc := range []struct {
		want   string
		change func(*forkRelease)
	}{
		{"missing predeploy transition V2 to V3", func(r *forkRelease) { r[1] = forkStep{} }},
		{"wrong Hub runtime", func(r *forkRelease) { r[1].hub = r[0].hub }},
		{"wrong Escrow runtime", func(r *forkRelease) { r[1].escrow = nil }},
		{"wrong Escrow runtime", func(r *forkRelease) { r[0].escrow = r[1].escrow }},
		{"missing V3 migration", func(r *forkRelease) { r[1].migrate = [4]byte{} }},
	} {
		bad := release
		tc.change(&bad)
		check(bad, tc.want)
	}
	unsupported, err := protocol.NewSchedule(1, start, upgrades, protocol.RuleTransition{From: 1, To: 2, Rules: v2}, protocol.RuleTransition{From: 1, To: 3, Rules: v3})
	if err != nil {
		t.Fatal(err)
	}
	plan.Schedule = unsupported
	check(release, "unsupported protocol version 3")
}
