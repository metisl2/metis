package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

func TestNativeRoleKeyViews(t *testing.T) {
	img := testgenesis.Approved(t)
	installed, err := img.BidState()
	if err != nil {
		t.Fatal(err)
	}
	base := &installedBase{Head: protocol.Head{H: 1}, Native: installed}
	v := &History{installedBackend: &installedBackend{image: img}}
	round := consensus.Round{Image: img, Native: &installed}
	check := func(t *testing.T, keys map[protocol.RouteIdentity]protocol.KeyRecord) {
		t.Helper()
		for index, key := range map[protocol.RouteIdentity]protocol.KeyRecord{protocol.ValidatorRoute(): installed.ValidatorKey, protocol.SequencerRoute(0): installed.Members[0].Key} {
			if keys[index] != key {
				t.Fatalf("role %v key differs from the installed state", index)
			}
			changed := keys[index]
			changed.KeyID[0] ^= 1
			keys[index] = changed
			if keys[index] == key {
				t.Fatalf("role %v test key did not change", index)
			}
		}
	}
	checkNative := func(head protocol.Head) {
		t.Helper()
		native, err := v.NativeAtHead(head)
		if err != nil {
			t.Fatal(err)
		}
		check(t, map[protocol.RouteIdentity]protocol.KeyRecord{protocol.ValidatorRoute(): native.ValidatorKey, protocol.SequencerRoute(0): native.Members[0].Key})
	}
	checkNative(protocol.Head{})
	v.base = base
	checkNative(base.Head)
	authority := round.RouteAuthority(false)
	check(t, map[protocol.RouteIdentity]protocol.KeyRecord{protocol.ValidatorRoute(): authority.Validator, protocol.SequencerRoute(0): authority.Sequencers[0]})
	delete(authority.Sequencers, 0)
	if round.RouteAuthority(false).Sequencers[0] != installed.Members[0].Key {
		t.Fatal("route mutation changed parent binding")
	}
}

func TestSnapshotPublicKeyOpenings(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	validator := validatorSigner(t, t.TempDir(), 7)
	t.Cleanup(func() { _ = validator.Close() })
	f.normal(f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 30000000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "appointValidator", fixtureAddress(f.other), f.revealPayment(4, f.keyID(validator.PublicKey()))))
	var snapshot chainsnapshot.Snapshot
	if err := snapshot.CaptureNative(*f.replica.native); err != nil {
		t.Fatal(err)
	}
	refs, err := snapshot.RegisteredKeys()
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		raw, err := f.n.PublicKey(ref)
		if err != nil {
			t.Fatal(err)
		}
		snapshot.PublicKeys = append(snapshot.PublicKeys, chainsnapshot.PublicKeyOpening{Key: ref, PublicKey: raw})
	}
	key := validator.Key().Record(protocol.NetworkInstanceID(f.n.image.NetworkInstanceID()))
	snapshot.PendingPublicKeys = []chainsnapshot.PublicKeyOpening{{Key: key, PublicKey: validator.PublicKey()}}
	enqueued := f.replica.CurrentHeader().Time
	for _, activation := range []uint64{enqueued, enqueued + 1} {
		schedule, err := protocol.NewSchedule(1, f.n.image.Execution.Timestamp, []protocol.ProtocolUpgrade{{Timestamp: activation, Version: 2}})
		if err != nil {
			t.Fatal(err)
		}
		ids, err := snapshot.PendingKeyIDs(schedule)
		if activation == enqueued && err == nil || activation > enqueued && (err != nil || !ids[key.KeyID]) {
			t.Fatalf("snapshot pending request decoder at %d: %v", activation, err)
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*chainsnapshot.Snapshot)
	}{
		{"missing registered key", func(s *chainsnapshot.Snapshot) { s.PublicKeys = s.PublicKeys[1:] }},
		{"substituted pending key", func(s *chainsnapshot.Snapshot) { s.PendingPublicKeys[0].PublicKey = f.other.PublicKey() }},
		{"unregistered pending key", func(s *chainsnapshot.Snapshot) { s.PendingPublicKeys[0].Key.KeyID[0] ^= 1 }},
		{"duplicate pending key", func(s *chainsnapshot.Snapshot) {
			s.PendingPublicKeys = append(s.PendingPublicKeys, s.PendingPublicKeys[0])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := snapshot
			bad.PendingPublicKeys = append([]chainsnapshot.PublicKeyOpening(nil), snapshot.PendingPublicKeys...)
			tc.mutate(&bad)
			if err := f.replica.restoreSnapshotPublicKeys(&bad); err == nil {
				t.Fatal("accepted an invalid snapshot key opening")
			}
		})
	}
	if _, err := f.replica.PublicKey(key); !errors.Is(err, protocol.ErrPublicKeyUnavailable) {
		t.Fatalf("rejected inputs produced a stored pending key: %v", err)
	}
	if err := f.replica.restoreSnapshotPublicKeys(&snapshot); err != nil {
		t.Fatal(err)
	}
	if raw, err := f.replica.PublicKey(key); err != nil || !bytes.Equal(raw, validator.PublicKey()) || requestAt(t, f.replica.native, 1).Status != state.PendingKey {
		t.Fatalf("accepted snapshot preimage did not preserve pending state: %v", err)
	}
}

func TestSnapshotExecutionTargetWithoutOutbox(t *testing.T) {
	img := testgenesis.Approved(t)
	f := newRequestNodes(t, img)
	f.normal()
	dir := t.TempDir()
	n := installed(t, dir, img)
	if err := n.Import(t.Context(), f.steps[0].Record); err != nil {
		t.Fatal(err)
	}
	signed, err := n.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	if n.frozen.Outbox != (common.Address{}) || n.CurrentHeader().GasLimit != 60_000_000 {
		t.Fatal("expected 60M without Outbox")
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	for _, target := range []uint64{30_000_000, 90_000_000} {
		// Recommit both sides so the only inconsistency is G > T.
		native := *f.n.native
		native.Execution.TargetGasLimit = target
		if err := native.RestoreCommitments(); err != nil {
			t.Fatal(err)
		}
		saved := durableSnapshot{Base: chainsnapshot.Base{Header: signed.Header}}
		if err := saved.Base.CaptureNative(native); err != nil {
			t.Fatal(err)
		}
		head := f.n.Head()
		head.ConsensusRoot = common.Hash(native.Tree.Root())
		saved.Base.Header.ConsensusRoot = head.ConsensusRoot
		root, err := protocol.HashTreeRoot(&saved.Base.Header)
		if err != nil {
			t.Fatal(err)
		}
		head.BlockID = common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
		encoded, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		var restored durableSnapshot
		if err := json.Unmarshal(encoded, &restored); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			node    *Node
			base    durableSnapshot
			install bool
		}{{f.n, saved, true}, {restarted, restored, false}} {
			got, err := tc.node.authenticateSnapshot(&tc.base.Base, tc.base.Trust, checkpoint.VerifiedAccepted{StateAnchor: head.Anchor(protocol.OutboxCheckpoint{})}, tc.install)
			if target < 60_000_000 {
				if err == nil || err.Error() != "invalid execution parameters or parent gas limit" {
					t.Fatalf("invalid target, install=%t: %v", tc.install, err)
				}
			} else if err != nil || got.Head != head || got.Native.Execution.TargetGasLimit != target {
				t.Fatalf("mid-ramp restore, install=%t: %v", tc.install, err)
			}
		}
	}
}

// The gate supplies two independently installed nodes. recovered obtained the
// official record bytes from Ethereum DA and replayed them from Genesis.
func TestFinalizedSnapshot(t *testing.T) {
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires settlement snapshot archive")
	}
	img := testgenesis.Approved(t)
	ctx := t.Context()
	work := filepath.Dir(run)
	full := filepath.Join(run, "full")
	if crash := os.Getenv("METIS_SNAPSHOT_CRASH"); crash != "" {
		err := runSnapshotJob(os.Getenv("METIS_SNAPSHOT_RETRY"), img, nil, func(stage string) {
			if stage == crash {
				os.Exit(73)
			}
		})
		t.Fatalf("snapshot crash point unreachable: %v", err)
	}
	n, err := OpenNode(full, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if n != nil {
			_ = n.Close()
		}
	}()
	base := n.base
	if base == nil || n.head.H != 2 {
		t.Fatal("expected H2 snapshot")
	}
	checkAnchorFees := func(t *testing.T, n *Node, client *rpc.Client) {
		t.Helper()
		ctx := t.Context()
		hash, e := base.Head.ExecutionHash, base.Head.E
		header := n.GetHeader(hash, e)
		body := rawdb.ReadBody(n.el, hash, e)
		if header == nil || body == nil || len(body.Transactions) == 0 ||
			header.TxHash == types.EmptyTxsHash || header.ReceiptHash == types.EmptyReceiptsHash {
			t.Fatal("fee snapshot fixture requires a transaction-bearing anchor")
		}
		if rawdb.HasReceipts(n.el, hash, e) {
			t.Fatal("snapshot supplied historical anchor receipts")
		}
		for _, key := range [][]byte{archivedDAPriceKey(hash), storage.VaultFlowKey(hash)} {
			if present, err := n.cl.Has(key); err != nil || present {
				t.Fatalf("snapshot contains unexpected anchor key %q: present %v, %v", key, present, err)
			}
		}
		if _, err := storage.NewExecution(n.el, n.cl).BlockDAPrice(hash); !errors.Is(err, storage.ErrDAPriceUnavailable) {
			t.Fatal("snapshot historical DA price did not return unavailable", err)
		}
		if flows, err := n.InstalledView().VaultFlows(header); err == nil || flows != nil {
			t.Fatalf("snapshot served unavailable vault flows: %+v, %v", flows, err)
		}
		for _, tx := range body.Transactions {
			if rawdb.ReadTxLookupEntry(n.el, tx.Hash()) != nil {
				t.Fatalf("snapshot populated an anchor lookup for %s", tx.Hash())
			}
			var receipt json.RawMessage
			if err := client.CallContext(ctx, &receipt, "eth_getTransactionReceipt", tx.Hash()); err != nil || string(receipt) != "null" {
				t.Fatalf("snapshot anchor transaction %s: %s, %v", tx.Hash(), receipt, err)
			}
		}
		var receipts json.RawMessage
		err := client.CallContext(ctx, &receipts, "eth_getBlockReceipts", hash)
		code, ok := errors.AsType[rpc.Error](err)
		if !ok || code.ErrorCode() != -32001 || err.Error() != storage.ErrReceiptsUnavailable.Error() {
			t.Fatalf("snapshot nonempty anchor E%d: %s, %v", e, receipts, err)
		}
		// The same authenticated window includes the empty Genesis header.
		empty := n.GetHeaderByNumber(img.Execution.Number)
		if empty == nil || empty.TxHash != types.EmptyTxsHash || empty.ReceiptHash != types.EmptyReceiptsHash {
			t.Fatal("snapshot fixture requires an empty Genesis execution header")
		}
		if err := client.CallContext(ctx, &receipts, "eth_getBlockReceipts", empty.Hash()); err != nil || string(receipts) != "[]" {
			t.Fatalf("snapshot empty historical header: %s, %v", receipts, err)
		}
		t.Logf("snapshot anchor H%d/E%d %s: %d transactions, no local receipt, DA price, or vault flow rows", base.Head.H, e, hash, len(body.Transactions))
	}
	checkView := func(t *testing.T, n *Node) {
		t.Helper()
		ctx := t.Context()
		v, err := n.SettlementView()
		if err != nil || v.Safe != nil || v.FinalizedID != base.Trust.AcceptedID || v.Finalized == nil || *v.Finalized != base.Head || *v.ExecutionAnchors().Safe != base.Head {
			t.Fatalf("incorrect snapshot finality %+v %v", v, err)
		}
		pool, err := txpool.New(n.InstalledView, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pool.Close() }()
		server, err := metisrpc.NewServer(n.InstalledView, pool, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer server.Stop()
		client := rpc.DialInProc(server)
		defer client.Close()
		for _, tag := range []string{"safe", "finalized"} {
			var block struct{ Hash common.Hash }
			if err := client.CallContext(ctx, &block, "eth_getBlockByNumber", tag, false); err != nil || block.Hash != base.Head.ExecutionHash {
				t.Fatalf("%s block %s %v", tag, block.Hash, err)
			}
		}
		var quote protocol.DAFeeConfig
		if err := client.CallContext(ctx, &quote, "metis_getDAFeeConfig", hexutil.Uint64(base.Head.H)); err != nil || quote.Source.Head != base.Head || quote.Charged != nil || quote.ChargeUnavailable {
			t.Fatalf("fee quote at CL-only snapshot base: %+v, %v", quote, err)
		}
		var head protocol.Head
		if err = client.CallContext(ctx, &head, "metis_getCommonHead", hexutil.Uint64(1)); err == nil {
			t.Fatal("RPC served unavailable history")
		}
		if err = client.CallContext(ctx, &head, "metis_getCommonHead", hexutil.Uint64(2)); err != nil || head != base.Head {
			t.Fatal("RPC anchor mismatch", err)
		}
		checkAnchorFees(t, n, client)
	}
	checkView(t, n)
	if first := n.History().Ranges().FirstRecord; first != 0 {
		t.Fatalf("snapshot reported signed records before replay: %d", first)
	}
	if _, err := n.Records().InstalledHeadAt(1); err == nil {
		t.Fatal("served unavailable pre-anchor history")
	}
	ref, err := OpenNode(filepath.Join(work, "recovered"), img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ref.Close() }()
	// Supply the independently authenticated snapshot context to the Rust
	// replay gate. The Prepared parent alone lacks the source and Origin state.
	if len(base.Sources) != 0 || n.frozen.Outbox != (common.Address{}) {
		t.Fatal("expected the Genesis publication and no bridge at H2")
	}
	parent, err := json.Marshal(struct {
		Head                                  protocol.Head
		Published, Applied, OriginStorageRoot common.Hash
	}{base.Head, base.Source.parentRoot, base.Source.applied, base.OriginStorageRoot})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "approved-parent.json"), parent, 0600); err != nil {
		t.Fatal(err)
	}
	for e := ref.image.Execution.Number + 1; e <= ref.head.E; e++ {
		header := ref.GetHeaderByNumber(e)
		prefix := filepath.Join(run, fmt.Sprint(*header.SlotNumber))
		receipts, _, err := ref.ExecutionChain().BlockReceipts(header)
		if err != nil {
			t.Fatal(err)
		}
		values := make([]hexutil.Bytes, len(receipts))
		for i, r := range receipts {
			values[i], err = r.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		for ext, data := range map[string][]byte{".header.rlp": rawdb.ReadHeaderRLP(ref.el, header.Hash(), e), ".bal.rlp": rawdb.ReadAccessListRLP(ref.el, header.Hash(), e), ".receipts.json": encoded} {
			if err = os.WriteFile(prefix+ext, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	var feeBlocks []feeHistory
	for h := n.head.H + 1; h <= ref.head.H; h++ {
		b, err := os.ReadFile(filepath.Join(work, "history", fmt.Sprintf("%d.ssz", h)))
		if err != nil {
			t.Fatal(err)
		}
		w, err := storage.ReadWitness(ctx, ref.cl, h)
		if err != nil {
			t.Fatal(err)
		}
		source, err := storage.ReadArchiveSource(ref.cl, h)
		if err != nil {
			t.Fatal(err)
		}
		priorE := n.head.E
		if _, err = n.ReplayBundle(ctx, storage.ReplayBundle{Record: b, Witness: w, Source: source}, nil, nil); err != nil {
			t.Fatal(h, err)
		}
		if first := n.History().Ranges().FirstRecord; first != base.Head.H+1 {
			t.Fatalf("signed record coverage starts at %d, want %d", first, base.Head.H+1)
		}
		want, err := ref.Records().InstalledHeadAt(h)
		if err != nil || n.head != want {
			t.Fatalf("head H%d differs: %v", h, err)
		}
		if n.head.E > base.Head.E {
			header := ref.GetHeader(want.ExecutionHash, want.E)
			if n.CurrentHeader().GasUsed != header.GasUsed || !bytes.Equal(rawdb.ReadReceiptsRLP(n.el, want.ExecutionHash, want.E), rawdb.ReadReceiptsRLP(ref.el, want.ExecutionHash, want.E)) {
				t.Fatal("execution receipts differ")
			}
			if n.head.E > priorE && header.TxHash != types.EmptyTxsHash {
				fees := captureFeeHistory(t, ref, header)
				fees.assertTxLookup(t, ref, true)
				fees.assertBlock(t, n)
				fees.assertTxLookup(t, n, true)
				feeBlocks = append(feeBlocks, fees)
			}
		}
		t.Logf("H%d E%d BlockID %s CL %s EL %s", h, want.E, want.BlockID, want.ConsensusRoot, want.ExecutionRoot)
	}
	if err = n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(full, img)
	if err != nil {
		t.Fatal(err)
	}
	if n.head != ref.head {
		t.Fatal("cold start differs")
	}
	if len(feeBlocks) == 0 {
		t.Fatal("settlement snapshot fixture needs a fee-bearing post-anchor execution block")
	}
	for _, fees := range feeBlocks {
		fees.assertBlock(t, n)
		fees.assertTxLookup(t, n, true)
	}
	checkView(t, n)
	t.Run("finalized_unsigned_continuation", func(t *testing.T) {
		recovered, err := OpenNode(filepath.Join(run, "da-recovered"), img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = recovered.Close() }()
		if recovered.Head() != ref.Head() || recovered.Records().FirstRecord() != base.Head.H+1 {
			t.Fatal("DA recovery did not continue from the authenticated snapshot")
		}
		if first, err := recovered.Records().FirstSignedRecord(); err != nil || first != 0 {
			t.Fatal("expected snapshot continuation from unsigned DA", first, err)
		}
		for _, fees := range feeBlocks {
			fees.assertBlock(t, recovered)
			fees.assertTxLookup(t, recovered, true)
		}
		checkView(t, recovered)
	})
	raw, err := os.ReadFile(filepath.Join(run, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	trust := base.Trust
	early, err := jsonfile.Read[struct {
		ID           common.Hash
		Registration checkpoint.Registration
	}](filepath.Join(work, "window", "settlement-first.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, reason string
		edit         func(*chainsnapshot.Snapshot, *chainsnapshot.Trust)
	}{
		{"accepted", "accepted identity", func(_ *chainsnapshot.Snapshot, t *chainsnapshot.Trust) { t.AcceptedID[2] ^= 1 }},
		{"unregistered checkpoint", "registered id", func(_ *chainsnapshot.Snapshot, t *chainsnapshot.Trust) { t.RegisteredID[2] ^= 1 }},
		{"checkpoint before acceptance", "outside supported checkpoint history", func(s *chainsnapshot.Snapshot, t *chainsnapshot.Trust) {
			s.Registration = early.Registration
			t.RegisteredID = early.ID
		}},
		{"ledger", "consensus root", func(s *chainsnapshot.Snapshot, _ *chainsnapshot.Trust) { s.Ledger[0].Data[0] ^= 1 }},
		{"storage", "storage root", func(s *chainsnapshot.Snapshot, _ *chainsnapshot.Trust) {
			for i := range s.Accounts {
				if len(s.Accounts[i].Slots) > 0 {
					s.Accounts[i].Slots = s.Accounts[i].Slots[1:]
					return
				}
			}
		}},
		{"code", "account or code", func(s *chainsnapshot.Snapshot, _ *chainsnapshot.Trust) {
			for i := range s.Accounts {
				if len(s.Accounts[i].Code) > 0 {
					s.Accounts[i].Code = nil
					return
				}
			}
		}},
		{"ancestor", "ancestor mismatch", func(s *chainsnapshot.Snapshot, _ *chainsnapshot.Trust) { s.Headers[len(s.Headers)-1].Time++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s chainsnapshot.Snapshot
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatal(err)
			}
			selected := trust
			tc.edit(&s, &selected)
			dir := t.TempDir()
			err := InstallSnapshot(dir, img, &s, selected)
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected %s: %v", tc.reason, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "genesis")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published invalid checkpoint")
			}
		})
	}
	for _, existing := range []string{"signer", "genesis", "operator.json", "keystore", "operator.password"} {
		t.Run("existing_"+existing, func(t *testing.T) {
			var s chainsnapshot.Snapshot
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, existing)
			if err := os.WriteFile(path, []byte("prior responsibility"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := InstallSnapshot(dir, img, &s, trust); err == nil || err.Error() != "snapshot requires a fresh node directory: found "+existing {
				t.Fatal("wrong existing directory rejection", err)
			}
			prior, err := os.ReadFile(path)
			if err != nil || string(prior) != "prior responsibility" {
				t.Fatal("existing state changed", err)
			}
		})
	}
	for _, stage := range []string{"execution", "published", "installed"} {
		t.Run(stage, func(t *testing.T) {
			var s chainsnapshot.Snapshot
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			pending := filepath.Join(dir, snapshotInstallDir)
			if err := os.Mkdir(pending, 0700); err != nil {
				t.Fatal(err)
			}
			job, err := json.Marshal(snapshotJob{Snapshot: &s, Trust: trust})
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(pending, "job.json"), job, 0600); err != nil {
				t.Fatal(err)
			}
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFinalizedSnapshot$")
			child.Env = append(os.Environ(), "METIS_SNAPSHOT_CRASH="+stage, "METIS_SNAPSHOT_RETRY="+dir)
			out, err := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 73 {
				t.Fatalf("crash failed %v %s", err, out)
			}
			if stage != "installed" {
				if _, err := os.Stat(filepath.Join(dir, "genesis")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("partially published databases")
				}
				if err := CheckPendingSnapshot(dir, img); err != nil {
					t.Fatal("offline check rejected a resumable installation", err)
				}
			}
			if err = ResumeSnapshot(dir, img); err != nil {
				t.Fatal(err)
			}
			after, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = after.Close() }()
			if after.head != base.Head {
				t.Fatal("wrong restart head")
			}
			checkView(t, after)
		})
	}
}

// This source history publishes a successor at H1 and applies it to L1Origin
// at H4. The authenticated CL and EL views intentionally differ at H2.
func TestSnapshotSourceContinuation(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, dir)
	archive := installed(t, t.TempDir(), img)
	defer func() { _ = archive.Close() }()
	if err := archive.ReplayDirectory(t.Context(), dir, 2, nil); err != nil {
		t.Fatal(err)
	}
	h := archive.head
	signed, err := archive.Records().SignedHeaderAt(h.H)
	if err != nil {
		t.Fatal(err)
	}
	s := chainsnapshot.Base{Header: signed.Header}
	if err := s.CaptureNative(*archive.native); err != nil {
		t.Fatal(err)
	}
	if err := collectSnapshotSources(&s, archive.History(), h.H); err != nil {
		t.Fatal(err)
	}
	if len(s.Sources) != 1 || archive.source.applied == archive.source.parentRoot {
		t.Fatal("missing deferred source projection")
	}
	// Authenticate the component against the independent full-replay root.
	b, err := archive.authenticateSnapshot(&s, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{StateAnchor: h.Anchor(protocol.OutboxCheckpoint{})}, false)
	if err != nil || b.Source.applied != archive.source.applied || b.Source.parentRoot != archive.source.parentRoot {
		t.Fatal("source checkpoint mismatch", err)
	}
	// The accepted checkpoint must reproduce the same CL root when the ledger is rebuilt.
	box := protocol.OutboxCheckpoint{Present: true, Identity: common.Hash{1}, Root: common.Hash{2}, Count: 1}
	withOutbox := *archive.native
	if err := withOutbox.CommitOutbox(box); err != nil {
		t.Fatal(err)
	}
	root := common.Hash(withOutbox.Tree.Root())
	if _, err := s.NativeState(img, archive.source.parentRoot, root, box); err != nil {
		t.Fatal("snapshot with accepted Outbox", err)
	}
	for _, changed := range []protocol.OutboxCheckpoint{
		{},
		{Present: true, Identity: box.Identity, Root: box.Root, Count: 2},
	} {
		if _, err := s.NativeState(img, archive.source.parentRoot, root, changed); err == nil || !strings.Contains(err.Error(), "snapshot consensus root mismatch") {
			t.Fatal("snapshot with conflicting Outbox", err)
		}
	}
	archive.useBase(b)
	if err := archive.ReplayDirectory(t.Context(), dir, 5, nil); err != nil {
		t.Fatal(err)
	}
	if archive.source.applied != b.Source.parentRoot {
		t.Fatal("source projection did not advance")
	}
	s.Sources = nil
	if _, err := archive.authenticateSnapshot(&s, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{StateAnchor: h.Anchor(protocol.OutboxCheckpoint{})}, false); err == nil || !strings.Contains(err.Error(), "consensus root") {
		t.Fatal("accepted missing published source", err)
	}
}

// Use the installed head as the trusted checkpoint. This exercises state
// export, execution installation and Hub reconciliation independently of L1.
func restoreSnapshotAtHead(t *testing.T, src *Node, result protocol.ResultHeader) (*Node, *chainsnapshot.Base) {
	t.Helper()
	head := src.Head()
	var snap chainsnapshot.Snapshot
	snap.Header = result
	if err := snap.CaptureNative(*src.native); err != nil {
		t.Fatal(err)
	}
	if err := collectSnapshotSources(&snap.Base, src.History(), head.H); err != nil {
		t.Fatal(err)
	}
	for header := src.CurrentHeader(); header != nil; header = src.GetHeader(header.ParentHash, header.Number.Uint64()-1) {
		snap.Headers = append(snap.Headers, header)
		if header.Number.Uint64() == src.image.Execution.Number {
			break
		}
	}
	var err error
	snap.Body, err = rlp.EncodeToBytes(rawdb.ReadBody(src.el, head.ExecutionHash, head.E))
	if err != nil {
		t.Fatal(err)
	}
	snap.Accounts, err = execution.ExportState(src.el, src.trie, head.ExecutionRoot)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var loaded chainsnapshot.Snapshot
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatal(err)
	}
	restored := installed(t, t.TempDir(), src.image)
	t.Cleanup(func() {
		if err := restored.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := restored.installExecutionSnapshot(head.Anchor(protocol.OutboxCheckpoint{}), &loaded); err != nil {
		t.Fatal(err)
	}
	base, err := restored.authenticateSnapshot(&loaded.Base, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{StateAnchor: head.Anchor(protocol.OutboxCheckpoint{})}, false)
	if err != nil {
		t.Fatal(err)
	}
	restored.useBase(base)
	restored.historyBase = base
	if err := restored.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
	if restored.Head() != head {
		t.Fatal("restored snapshot changed the common head")
	}
	return restored, &loaded.Base
}

func TestKeyRevealFeeAtNormalSnapshot(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	ownerKey, err := crypto.ToECDSA(common.Hash{31: 4}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	applicant := fixtureAddress(f.other)
	f.normal(f.tx(3, crypto.PubkeyToAddress(ownerKey.PublicKey), 40_000_000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "authorizeSequencerCreation", applicant))

	n := f.replica
	head := n.Head()
	signed, err := n.Records().SignedHeaderAt(head.H)
	if err != nil {
		t.Fatal(err)
	}
	snap := chainsnapshot.Base{Header: signed.Header}
	if err := snap.CaptureNative(*n.native); err != nil {
		t.Fatal(err)
	}
	if err := collectSnapshotSources(&snap, n.History(), head.H); err != nil {
		t.Fatal(err)
	}
	base, err := n.authenticateSnapshot(&snap, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{StateAnchor: head.Anchor(protocol.OutboxCheckpoint{})}, false)
	if err != nil {
		t.Fatal(err)
	}
	before, err := n.InstalledView().DAFeeConfig(head.H)
	if err != nil || before.Charged == nil {
		t.Fatal("missing NORMAL charge before snapshot", err)
	}
	n.useBase(base)
	n.historyBase = base
	if err := n.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
	if _, err := n.InstalledView().InstalledHeadAt(head.H - 1); err == nil {
		t.Fatal("snapshot must hide pre-anchor history")
	}
	client := f.rpcClient()
	var config protocol.DAFeeConfig
	if err := client.CallContext(t.Context(), &config, "metis_getDAFeeConfig", hexutil.Uint64(head.H)); err != nil ||
		config.Source.Head != head || config.ProtocolVersion != before.ProtocolVersion || config.PriceWei == nil || *config.PriceWei != *before.PriceWei || config.Charged != nil || !config.ChargeUnavailable {
		t.Fatal("snapshot lost next DA quote or reported an unverifiable charge", err, config)
	}
	getter, err := f.hub.Pack("keyRevealDAFee")
	if err != nil {
		t.Fatal(err)
	}
	var fee hexutil.Bytes
	if err := client.CallContext(t.Context(), &fee, "eth_call", map[string]any{
		"to": f.n.frozen.Hub, "input": hexutil.Bytes(getter),
	}, "latest"); err != nil || len(fee) != 32 || !new(uint256.Int).SetBytes(fee).Eq(uint256.MustFromBig(f.keyRevealCharge())) {
		t.Fatalf("wrong Hub fee at snapshot: %x, %v", fee, err)
	}
	var admission metisrpc.KeyRevealAdmission
	if err := client.CallContext(t.Context(), &admission, "metis_getKeyRevealAdmission", applicant); err != nil ||
		admission.Head != head || !admission.CreationAuthorized || admission.PendingCreationSequence != 0 {
		t.Fatalf("wrong unused creation authorization at snapshot: %+v, %v", admission, err)
	}
}

// The checkpoint contains the published H1 source. Reconstructing the
// proof prefix additionally authenticates the unpublished H2 observation.
func TestSnapshotCandidateConflict(t *testing.T) {
	dir := t.TempDir()
	testarchive.Extract(t, "../internal/noderun/testdata/settlement-conflict.tar.gz", dir)
	img := testgenesis.ApprovedFrom(t, filepath.Join(dir, "source"))
	history := filepath.Join(dir, "history")
	src := installed(t, t.TempDir(), img)
	defer func() { _ = src.Close() }()
	ctx := t.Context()
	if err := src.ReplayDirectory(ctx, history, 2, nil); err != nil {
		t.Fatal(err)
	}
	h2, err := src.Records().InstalledReplay(2)
	if err != nil {
		t.Fatal(err)
	}
	snap := chainsnapshot.Base{Header: h2.Header}
	if err := snap.CaptureNative(*src.native); err != nil {
		t.Fatal(err)
	}
	if err := collectSnapshotSources(&snap, src.History(), 2); err != nil {
		t.Fatal(err)
	}
	dst := installed(t, t.TempDir(), img)
	defer func() { _ = dst.Close() }()
	if err := dst.ReplayDirectory(ctx, history, 1, nil); err != nil {
		t.Fatal(err)
	}
	checkpointHead := src.Head()
	base, err := dst.authenticateSnapshot(&snap, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{StateAnchor: checkpointHead.Anchor(protocol.OutboxCheckpoint{})}, true)
	if err != nil {
		t.Fatal(err)
	}
	dst.useBase(base)
	dst.historyBase = base
	if err := src.ReplayDirectory(ctx, history, 3, nil); err != nil {
		t.Fatal(err)
	}
	verifier, proof, load := installedTestRange(t, src, 1, 3)
	prefix := dst.GenesisArchiveCursor()
	for h := uint64(1); h <= 2; h++ {
		input, err := load(h)
		if err != nil {
			t.Fatal(err)
		}
		prefix, _, err = dst.History().AdvanceProvenArchiveCursor(ctx, prefix, &input.Record, storage.ReplayBundle{Source: input.Source, Witness: input.Witness})
		if err != nil {
			t.Fatal(err)
		}
	}
	wrong := prefix
	wrong.Head.ConsensusRoot[0] ^= 1
	if _, err := dst.ResumeAfterSnapshot(wrong, dst.CurrentArchiveCursor()); err == nil || dst.Halted() {
		t.Fatal("accepted a reconstructed checkpoint with a different CL root")
	}
	conflict, err := os.ReadFile(filepath.Join(history, "2.conflict.json"))
	if err != nil {
		t.Fatal(err)
	}
	err = dst.InstallSignatureRange(ctx, verifier, &proof, func(h uint64) (EvidenceHeight, error) {
		in, err := load(h)
		if h == 3 {
			in.Source = conflict
		}
		return in, err
	})
	if !errors.Is(err, consensus.ErrSafetyHalt) || !dst.Halted() || dst.Head() != checkpointHead {
		t.Fatal("lost the H2 observation crossing a snapshot", dst.Head().H, err)
	}
}

func TestFinalizedSnapshotSignatureRange(t *testing.T) {
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires settlement snapshot archive")
	}
	work := filepath.Dir(run)
	img := testgenesis.ApprovedFrom(t, filepath.Join(work, "source"))
	snap, err := jsonfile.Read[chainsnapshot.Snapshot](filepath.Join(run, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	trust, err := jsonfile.Read[chainsnapshot.Trust](filepath.Join(run, "trust.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir()
	if err := InstallSnapshot(path, img, &snap, trust); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	native := installed(t, t.TempDir(), img)
	defer func() { _ = native.Close() }()
	t.Run("preserve existing signer", func(t *testing.T) {
		dir := t.TempDir()
		journal := filepath.Join(dir, "signer")
		validator := signerWithSource(t, journal, 1, true, img.Schedule)
		if err := native.CheckSigningHistory(validator); err != nil {
			t.Fatal(err)
		}
		o, err := native.open(native.Head().Time+1, protocol.FirstAttempt)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := native.PublicPlan(o.PublicationPlan)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := validator.SignOpen(ctx, &o, plan); err != nil {
			t.Fatal(err)
		}
		if err := validator.Close(); err != nil {
			t.Fatal(err)
		}
		if err := InstallSnapshot(dir, img, &snap, trust); err == nil || !strings.Contains(err.Error(), "fresh node directory: found signer") {
			t.Fatal("snapshot accepted a prior journal", err)
		}
		validator = signerWithSource(t, journal, 1, true, img.Schedule)
		defer func() { _ = validator.Close() }()
		duty, err := validator.AuctionDuty(o.Height, o.Attempt)
		if err != nil || duty.Open == nil || *duty.Open != o {
			t.Fatal("snapshot lost the previous signing duty", err)
		}
	})
	if err := native.ReplayDirectory(ctx, filepath.Join(work, "history"), 5, nil); err != nil {
		t.Fatal(err)
	}
	routeID := common.Hash{5}
	j, err := da.InstalledSignatureJournal(ctx, 1, 5, 1, img.Schedule, native.Records())
	if err != nil {
		t.Fatal(err)
	}
	proof := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: routeID, VerifyingKeyID: routeID, FormatID: routeID, PublicValues: j.Bytes(), Proof: []byte{1}}
	dst, err := OpenNode(path, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if dst != nil {
			_ = dst.Close()
		}
	}()
	if dst.Head().H != 2 || dst.Records().FirstRecord() != 0 {
		t.Fatal("expected H2 checkpoint with no installed records")
	}
	// Build a delayed, signed Open against the actual checkpoint parent.
	next, err := native.Records().InstalledReplay(dst.Head().H + 1)
	if err != nil {
		t.Fatal(err)
	}
	o, err := dst.open(next.BuildContext().OpenTime+1, next.Attempt())
	if err != nil {
		t.Fatal(err)
	}
	validator := signerWithSource(t, t.TempDir(), 1, true, img.Schedule)
	defer func() { _ = validator.Close() }()
	late := protocol.PublicAuction{Open: o, OpenSignature: auctionTestSignature(t, validator, protocol.OpenSigning, &o)}
	load := func(h uint64) (EvidenceHeight, error) {
		b, err := native.ExportBundle(h)
		if err != nil {
			return EvidenceHeight{}, err
		}
		r, err := native.Records().InstalledReplay(h)
		return EvidenceHeight{Record: r, Source: b.Source, Witness: b.Witness}, err
	}
	t.Run("preserve observed Open on reinstall", func(t *testing.T) {
		dir := t.TempDir()
		if err := InstallSnapshot(dir, img, &snap, trust); err != nil {
			t.Fatal(err)
		}
		n, err := OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.ObserveSignedOpen(&protocol.SignedOpen{Open: o, Signature: late.OpenSignature}); err != nil {
			t.Fatal(err)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		if err := InstallSnapshot(dir, img, &snap, trust); err == nil || !strings.Contains(err.Error(), "fresh node directory") {
			t.Fatal("accepted reinstall over an observed Open", err)
		}
		n, err = OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		if err := n.InstallSignatureRange(ctx, testRangeVerifier{j}, &proof, load); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != dst.Head() {
			t.Fatal("proof crossed an observed Open at the checkpoint", err)
		}
		evidence, err := storage.ReadConflictEvidence(n.cl)
		if err != nil || len(evidence) == 0 {
			t.Fatal("missing proof conflict evidence", err)
		}
	})
	if err := dst.InstallSignatureRange(ctx, testRangeVerifier{j}, &proof, load); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	dst, err = OpenNode(path, img)
	if err != nil {
		t.Fatal(err)
	}
	if dst.Records().FirstRecord() != 3 || dst.Head() != native.Head() || dst.SourceStatus() != native.SourceStatus() {
		t.Fatal("proof suffix differs from native or changed the snapshot history boundary")
	}
	if err := dst.CheckSigningHistory(validator); err == nil {
		t.Fatal("checkpoint suffix opened signing")
	}
	if err := dst.ObserveInstalledAuction(&late); !errors.Is(err, consensus.ErrSafetyHalt) || !dst.Halted() || dst.Head() != native.Head() {
		t.Fatal("missing late Open conflict after snapshot and proof recovery", err)
	}
	evidence, err := storage.ReadConflictEvidence(dst.cl)
	if err != nil || !bytes.Contains(evidence, late.OpenSignature) {
		t.Fatal("missing delayed Open after snapshot recovery", err)
	}
}
