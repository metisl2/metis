package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

// Constructor STATICCALLs latest() and saves its stateRoot in slot zero.
func originReader(t *testing.T, n *Node, s *rolesigner.Signer, nonce uint64) []byte {
	t.Helper()
	code := append([]byte{0x63}, crypto.Keccak256([]byte("latest()"))[:4]...)
	code = append(code, 0x60, 0xe0, 0x1b, 0x5f, 0x52, 0x60, 0xc0, 0x5f, 0x60, 4, 0x5f, 0x73)
	code = append(code, n.frozen.Origin[:]...)
	code = append(code, 0x5a, 0xfa, 0x50, 0x60, 0x60, 0x51, 0x5f, 0x55, 0)
	tx, err := types.SignNewTx(fixtureFor(s).key, types.LatestSigner(n.config), &types.DynamicFeeTx{ChainID: n.config.ChainID, Nonce: nonce, Gas: 500000, GasFeeCap: big.NewInt(2000000000), GasTipCap: big.NewInt(1), Data: code})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func checkOriginReader(t *testing.T, n *Node, s *rolesigner.Signer, nonce uint64, expected l1source.Anchor) {
	t.Helper()
	db, err := elstate.New(n.head.ExecutionRoot, n.db)
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.CreateAddress(fixtureAddress(s), nonce)
	if got := db.GetState(addr, common.Hash{}); got != expected.State {
		t.Fatalf("origin reader nonce %d got %s want %s", nonce, got, expected.State)
	}
	latest, _, err := runtime.Call(n.frozen.Origin, crypto.Keccak256([]byte("latest()"))[:4], &runtime.Config{ChainConfig: n.config, BlockNumber: new(big.Int).SetUint64(n.head.E), Time: n.CurrentHeader().Time, State: db})
	if err != nil || !bytes.Equal(latest, n.image.ParentProjection(expected)) {
		t.Fatal("latest differs from the full parent projection", err)
	}
}

func stageSourceFixture(t *testing.T, n, replica *Node, h *l1source.History) {
	t.Helper()
	for _, node := range []*Node{n, replica} {
		if err := node.StageHistory(h); err != nil {
			t.Fatal(err)
		}
	}
	a, err := h.Successor(n.image.SourceAuthority(), n.source.parent)
	if err != nil {
		t.Fatal(err)
	}
	root, err := n.image.AnchorRoot(a)
	if err != nil {
		t.Fatal(err)
	}
	o, err := n.open(n.head.Time+1, 1)
	if err != nil {
		t.Fatal(err)
	}
	input := &protocol.Quote{BidGwei: 1}
	inherit, err := n.PreExecuteNormal(t.Context(), &o, 0, input)
	if err != nil {
		t.Fatal(err)
	}
	o.PublicationPlan = root
	update, err := n.PreExecuteNormal(t.Context(), &o, 0, input)
	if err != nil {
		t.Fatal(err)
	}
	if update.Execution.Block.Hash() != inherit.Execution.Block.Hash() {
		t.Fatal("publication changed current execution")
	}
	if len(h.Execution) == 0 {
		t.Fatal("source fixture must skip at least one execution block")
	}
	corrupted := *h
	corrupted.Execution = corrupted.Execution[1:]
	if err := n.StageHistory(&corrupted); err == nil || n.halted {
		t.Fatal("incomplete ancestry should reject only the update")
	}
	if alt := os.Getenv("METIS_ALTERNATE_HISTORY"); alt != "" {
		other, err := jsonfile.Read[l1source.History](alt)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(other.Evidence.Light.Data.Aggregate.Signature[:], h.Evidence.Light.Data.Aggregate.Signature[:]) {
			t.Fatal("identical finality signatures")
		}
		if err = replica.StageHistory(&other); err != nil {
			t.Fatal(err)
		}
		if _, err = replica.round().ValidateOpen(o); err != nil {
			t.Fatal(err)
		}
	}
}

func committeeImage(t *testing.T, raw []byte) *genesis.Image {
	t.Helper()
	var a map[string]json.RawMessage
	data, err := os.ReadFile("../spec/genesis/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &a); err != nil {
		t.Fatal(err)
	}
	var light l1source.LightClientAuthority
	if err = json.Unmarshal(a["lightClient"], &light); err != nil {
		t.Fatal(err)
	}
	light.Checkpoint = common.HexToHash("0x7ae5f5b237cfb77c0f61ac98b0c24b5fc762a2f7735e8a20897e7a991dccf2e3")
	a["lightClient"], err = json.Marshal(light)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	auth := filepath.Join(dir, "authority.json")
	proof := filepath.Join(dir, "evidence.json")
	if err = os.WriteFile(auth, authority, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(proof, raw, 0600); err != nil {
		t.Fatal(err)
	}
	img, err := genesis.Build("../spec/genesis/manifest.json", auth, proof, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func TestAuthenticatedFinalityHalt(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/committee-transition.json")
	if err != nil {
		t.Fatal(err)
	}
	var e struct {
		l1source.Evidence
		ConflictingFinality json.RawMessage
	}
	if err = json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	img := committeeImage(t, raw)
	dir := t.TempDir()
	n := installed(t, dir, img)
	if err = json.Unmarshal(e.ConflictingFinality, &e.Light); err != nil {
		t.Fatal(err)
	}
	t.Run("archive conflict authority", func(t *testing.T) {
		if _, err := OpenArchiveRecovery(t.Context(), t.TempDir(), img, nil); err == nil {
			t.Fatal("archive recovery without an evidence destination")
		}
		for _, conflict := range []RecoveryConflict{
			{image: img},
			{image: new(genesis.Image), evidence: e.ConflictingFinality},
		} {
			if err := n.HaltFromRecovery(conflict); err == nil || errors.Is(err, consensus.ErrSafetyHalt) || n.Halted() {
				t.Fatal("accepted missing or unrelated recovery evidence", err)
			}
		}
	})
	t.Run("download requires independent confirmation", func(t *testing.T) {
		local := installed(t, t.TempDir(), img)
		defer func() { _ = local.Close() }()
		proof := l1source.History{Evidence: e.Evidence}
		check := func() error {
			t.Helper()
			data, err := json.Marshal(proof)
			if err != nil {
				t.Fatal(err)
			}
			return local.ConfirmArchiveConflict(local.CurrentArchiveCursor(), data)
		}
		proof.Evidence.Light.Data.Finalized.Beacon.ProposerIndex++
		if err := check(); err == nil || local.Halted() {
			t.Fatal("unverified contradiction", err)
		}
		proof.Evidence.Light.Data.Finalized.Beacon.ProposerIndex--
		if err := check(); !errors.Is(err, consensus.ErrSafetyHalt) || !local.Halted() || local.Head().H != 0 {
			t.Fatal("verified contradiction", err)
		}
	})
	t.Run("rolling conflict before node halt", func(t *testing.T) {
		database := t.TempDir()
		n := installed(t, database, img)
		history := &l1source.History{Evidence: e.Evidence}
		data, err := json.Marshal(history)
		if err != nil {
			t.Fatal(err)
		}
		archive := n.OpenL1Archive(0)
		if err := archive.OfferWitness(img.Anchor(), data, img.AnchorRoot, time.Now()); !errors.Is(err, l1source.ErrFinalityConflict) {
			t.Fatal("independent rolling conflict was not durable", err)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		n, err = OpenNode(database, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		if n.Halted() || n.l1Archive != nil {
			t.Fatal("expected a rolling-only halt before collector startup")
		}
		if err := n.checkHistoryDuties(1, 1); !errors.Is(err, l1source.ErrFinalityConflict) {
			t.Fatal("GC ignored durable rolling halt", err)
		}
		if err := n.RestoreHistoryCoverage(1, history); !errors.Is(err, l1source.ErrFinalityConflict) {
			t.Fatal("offline repair ignored durable rolling halt", err)
		}
	})
	if err = n.StageHistory(&l1source.History{Evidence: e.Evidence}); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal(err)
	}
	if err = n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	if !n.halted || n.Head().H != 0 || !errors.Is(n.Import(t.Context(), nil), consensus.ErrSafetyHalt) {
		t.Fatal("conflicting finalized anchor did not halt after restart")
	}
}

func archivedSourceDirectory(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	archive := os.Getenv("METIS_SOURCE_HISTORY_ARCHIVE")
	if archive == "" {
		archive = "../spec/testvectors/source-history.tar.gz"
	}
	testarchive.Extract(t, archive, dir)
	return dir
}

func TestFinalizedReplayRetainsSource(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	destination := t.TempDir()
	n := installed(t, destination, image)
	src, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "1.ssz"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	input, err := record.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	if err := n.StageHistory(&src); err != nil {
		t.Fatal(err)
	}
	changed := *record
	changed.Selection.AuctionID[0] ^= 1
	if _, err := changed.NativeReplay(); err == nil || n.Head().H != 0 {
		t.Fatalf("installed replay with mismatched Selection commitment: %v", err)
	}
	if err := n.ApplyAcceptedReplay(t.Context(), &input); err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	// This isolated transition never received an authenticated settlement.
	// Its durable History must survive, but cannot authorize unsigned replay.
	if reopened, err := OpenNode(destination, image); err == nil {
		_ = reopened.Close()
		t.Fatal("reopened bare Accepted marker")
	}
	db, err := pebble.New(filepath.Join(destination, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	got, err := storage.ReadArchiveSource(db, 1)
	want, marshalErr := json.Marshal(&src)
	if err != nil || marshalErr != nil || !bytes.Equal(got, want) {
		t.Fatalf("unsigned replay source unavailable after restart: %v", errors.Join(err, marshalErr))
	}
}

// An identical older record is an idempotent network delivery, but cannot
// advance a numbered offline archive.
func TestReplayDirectoryRequiresNextHeight(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, 1, nil); err != nil {
		t.Fatal(err)
	}
	_, published := n.PublishedL1Anchor()
	if exists, err := n.cl.Has(storage.SourceWitnessKey(n.image.GenesisAnchorRoot(), published)); err != nil || exists {
		t.Fatalf("Replay kept a second durable staged witness: %v", err)
	}
	if bundle, err := n.ExportBundle(1); err != nil || len(bundle.Source) == 0 {
		t.Fatalf("installed Replay Source missing: %v", err)
	}
	before := n.Head()
	if err := os.Rename(filepath.Join(dir, "1.ssz"), filepath.Join(dir, "2.ssz")); err != nil {
		t.Fatal(err)
	}
	if err := n.ReplayDirectory(t.Context(), dir, 2, nil); err == nil || n.Head() != before {
		t.Fatalf("replayed an older record at height 2: head %v, error %v", n.Head(), err)
	}
}

func TestSourceInstallRecovery(t *testing.T) {
	t.Parallel()
	const crashDB = "METIS_SOURCE_CRASH_DB"
	const receivedSource = "METIS_SOURCE_CRASH_RECEIVED"
	const exitAfterExecution = 73
	if path := os.Getenv(crashDB); path != "" {
		img := testgenesis.Approved(t)
		n, err := OpenNode(path, img)
		if err != nil {
			t.Fatal(err)
		}
		n.afterSync = func(stage string) {
			if stage == "execution" || (stage == "live-receipt" && os.Getenv(receivedSource) == "gossip") {
				os.Exit(exitAfterExecution)
			}
		}
		dir := os.Getenv("METIS_GENESIS_SOURCE_DIR")
		if os.Getenv(receivedSource) != "" {
			raw, err := os.ReadFile(filepath.Join(dir, "1.ssz"))
			if err != nil {
				t.Fatal(err)
			}
			source, err := os.ReadFile(filepath.Join(dir, "1.history.json"))
			if err != nil {
				t.Fatal(err)
			}
			retain := func(h protocol.SignedHeader) error {
				signed, err := protocol.MarshalSSZ(&h)
				if err != nil {
					return err
				}
				_, err = n.FirstLiveReceipt(h.Header.Height, signed, time.Unix(int64(h.Header.Time)+4, 123))
				return err
			}
			if os.Getenv(receivedSource) == "gossip" {
				record, err := protocol.DecodeRecord(raw)
				if err != nil {
					t.Fatal(err)
				}
				h := protocol.SignedHeader{Header: record.Header, Signature: record.Signature}
				t.Fatal("failed to interrupt live header observation", n.ObserveNextHeader(h, func() error { return retain(h) }))
			}
			_, err = n.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw, Source: source}, nil, nil, nil, retain)
			t.Fatal("failed to interrupt signed replay", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "4.ssz"))
		if err != nil {
			t.Fatal(err)
		}
		t.Fatal("failed to interrupt durable EL installation", n.Import(t.Context(), raw))
	}
	dir := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, dir)
	crash := func(t *testing.T, dbDir, receive string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSourceInstallRecovery$")
		cmd.Env = append(os.Environ(), crashDB+"="+dbDir, "METIS_GENESIS_SOURCE_DIR="+dir)
		cmd.Env = append(cmd.Env, receivedSource+"="+receive)
		output, err := cmd.CombinedOutput()
		var status *exec.ExitError
		if !errors.As(err, &status) || status.ExitCode() != exitAfterExecution {
			t.Fatalf("crash subprocess: %s %v", output, err)
		}
	}
	checkReceipt := func(t *testing.T, n *Node) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, "1.ssz"))
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		signed, err := protocol.MarshalSSZ(&protocol.SignedHeader{Header: r.Header, Signature: r.Signature})
		if err != nil {
			t.Fatal(err)
		}
		timely := time.Unix(int64(r.Header.Time), 0)
		got, err := n.FirstLiveReceipt(1, signed, timely)
		if err != nil || !got.Equal(timely.Add(4*time.Second+123*time.Nanosecond)) {
			t.Fatalf("duplicate after restart replaced first late receipt: %v, %v", got, err)
		}
	}
	t.Run("gossip receipt before observation", func(t *testing.T) {
		dbDir := t.TempDir()
		if err := installed(t, dbDir, img).Close(); err != nil {
			t.Fatal(err)
		}
		crash(t, dbDir, "gossip")
		n, err := OpenNode(dbDir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		if n.observed != nil || n.Head().H != 0 {
			t.Fatal("crash did not precede observation")
		}
		checkReceipt(t, n)
	})
	t.Run("received source", func(t *testing.T) {
		dbDir := t.TempDir()
		if err := installed(t, dbDir, img).Close(); err != nil {
			t.Fatal(err)
		}
		crash(t, dbDir, "publication")
		n, err := OpenNode(dbDir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		received, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
		if err != nil {
			t.Fatal(err)
		}
		want, err := received.Successor(img.SourceAuthority(), img.Anchor())
		if err != nil {
			t.Fatal(err)
		}
		checkReceipt(t, n)
		b, err := n.ExportSignedReplay(1)
		if err != nil {
			t.Fatal(err)
		}
		source, err := json.Marshal(received)
		got, _ := n.PublishedL1Anchor()
		if err != nil || !bytes.Equal(b.Source, source) || got.Execution != want.Execution || n.Head().H != 1 || n.Head().E != 1 {
			t.Fatalf("did not recover the signed UPDATE and its received source proof: %+v, %v", n.Head(), err)
		}
	})
	dbDir := t.TempDir()
	n := installed(t, dbDir, img)
	rolling := n.OpenL1Archive(l1source.DefaultAnchorMaturity)
	defer func() { _ = n.Close() }()
	reader := sequencerSigner(t, t.TempDir(), 3)
	defer func() { _ = reader.Close() }()
	first, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	firstAnchor, err := first.Successor(img.SourceAuthority(), img.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	for height := 1; height <= 5; height++ {
		base := filepath.Join(dir, strconv.Itoa(height))
		read := func(path string) []byte {
			t.Helper()
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		record := read(base + ".ssz")
		witness := read(base + ".witness.rlp")
		if height <= 2 {
			before := n.head
			custody := n.native.Custody
			if _, err := n.VerifyWitness(t.Context(), record, witness); err == nil {
				t.Fatal("accepted signed UPDATE without a source witness")
			}
			if err := n.Import(t.Context(), record); err == nil || n.native.Custody != custody || n.head != before {
				t.Fatal("unavailable public plan changed native state")
			}
			path := base + ".history.json"
			if height == 1 {
				path = base + ".alternate.history.json"
			}
			h, err := jsonfile.Read[l1source.History](path)
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(record)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(h)
			if err != nil {
				t.Fatal(err)
			}
			if err = rolling.AcceptWitness(n.source.parent, n.source.parentRoot, r.Open.PublicationPlan, raw, img.AnchorRoot, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		want, err := n.VerifyWitness(t.Context(), record, witness)
		if err != nil {
			t.Fatal(err)
		}
		if height == 4 {
			if err = n.Close(); err != nil {
				t.Fatal(err)
			}
			crash(t, dbDir, "")
			metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "full", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			n, err = OpenNodeContext(metrics.Context(t.Context()), dbDir, img)
			if err != nil {
				t.Fatal(err)
			}
			if testutil.ToFloat64(metrics.Installed.WithLabelValues("normal")) != 1 || testutil.ToFloat64(metrics.Publications.WithLabelValues("update")) != 1 || testutil.CollectAndCount(metrics.LastAdvance) != 1 {
				t.Fatal("WAL recovery must observe exactly the newly published H4")
			}
			if view := n.History(); view.Head() != want || view.SourceStatus() != n.SourceStatus() {
				t.Fatal("recovered published metrics view does not match the verified head and L1 source")
			}
		}
		parentPrice := n.daPrice()
		if err = n.Import(t.Context(), record); err != nil || n.Head() != want {
			t.Fatalf("install H%d: %v", height, err)
		}
		if height == 1 {
			checkPublicationFees(t, n, reader, parentPrice)
		}
		db, err := elstate.New(n.head.ExecutionRoot, n.db)
		if err != nil {
			t.Fatal(err)
		}
		expected := img.Anchor()
		if height >= 4 {
			expected = firstAnchor
		}
		if height == 4 {
			block := n.ExecutionChain().GetBlock(want.ExecutionHash, want.E)
			var stored common.Hash
			trace := n.InstalledView().TraceTransaction
			err := trace(t.Context(), block.Transactions()[0].Hash(), &tracing.Hooks{OnOpcode: func(_ uint64, op byte, _, _ uint64, scope tracing.OpContext, _ []byte, _ int, _ error) {
				if vm.OpCode(op) == vm.SSTORE {
					stack := scope.StackData()
					stored = stack[len(stack)-2].Bytes32()
				}
			}})
			if err != nil || stored != firstAnchor.State {
				t.Fatalf("trace did not store applied parent origin: %s, %v", stored, err)
			}
		}
		checkOriginReader(t, n, reader, n.head.E-1, expected)
		slot := db.GetState(n.frozen.Origin, common.Hash{})
		seq := binary.BigEndian.Uint64(slot[24:])
		if (height < 4 && seq != 0) || (height >= 4 && seq != 1) {
			t.Fatalf("ring applied %d times at H%d", seq, height)
		}
	}
	// An installed database can reconstruct an absent derived row from the same block.
	header := n.CurrentHeader()
	indexed, err := n.InstalledView().VaultFlows(header)
	if err != nil {
		t.Fatal(err)
	}
	key := storage.VaultFlowKey(header.Hash())
	if err = n.cl.Delete(key); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := n.InstalledView().VaultFlows(header)
	if err != nil {
		t.Fatal(err)
	}
	original, err := json.Marshal(indexed)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := json.Marshal(rebuilt)
	if err != nil || !bytes.Equal(original, restored) {
		t.Fatal("rebuilt vault index differs", err)
	}
	// Re-query old parent prices after later installations and crash recovery.
	for h := uint64(0); h <= 3; h++ {
		expected := firstAnchor
		if h == 0 {
			expected = img.Anchor()
		}
		cfg, err := n.InstalledView().DAFeeConfig(h)
		if err != nil || cfg == nil || cfg.Source.Head.H != h || cfg.Source.ExecutionHash != expected.Execution || cfg.Source.BaseFee.Cmp(expected.BaseFee) != 0 || cfg.Source.BlobBaseFee.Cmp(expected.BlobFee) != 0 || cfg.PriceWei == nil || *cfg.PriceWei != cfg.Parameters.Price(expected.BaseFee, expected.BlobFee) {
			t.Fatalf("fee config at H%d: %+v, %v", h, cfg, err)
		}
	}
	if err := n.StageHistory(&first); !errors.Is(err, l1source.ErrNotSuccessor) || n.halted {
		t.Fatal("consistent old finalized observation should only reject the UPDATE", err)
	}
	// Exercise an intermediate point inside the published interval, distinct
	// from either of its endpoints. Both chains include the same predecessor.
	ancestor := l1source.Anchor{
		BeaconSlot: first.Beacon[0].Slot, Finality: first.Beacon[0].Hash(),
		Number: first.Execution[0].Number.Uint64(), Execution: first.Execution[0].Hash(),
	}
	if err := n.working().checkOlderSource(ancestor); !errors.Is(err, l1source.ErrNotSuccessor) {
		t.Fatal("lost an intermediate historical ancestor", err)
	}
	ancestor.Finality[0] ^= 1
	if err := n.working().checkOlderSource(ancestor); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("missed contradiction within an already published interval", err)
	}
}

func TestFrozenSourceAttempt(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, dir)
	database := t.TempDir()
	n := installed(t, database, img)
	defer func() { _ = n.Close() }()
	load := func(file string) l1source.History {
		t.Helper()
		h, err := jsonfile.Read[l1source.History](filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	first, second := load("1.history.json"), load("2.history.json")
	if err := n.StageHistory(&first); err != nil {
		t.Fatal(err)
	}
	s := validatorSigner(t, t.TempDir(), 1)
	defer func() { _ = s.Close() }()
	clock := testClock(n.head.Time)
	// The ordinary Genesis-only reference cannot authorize an UPDATE.
	if _, _, err := n.auction().SignOpen(t.Context(), &clock, s, protocol.FirstAttempt); err == nil {
		t.Fatal("signed before independent confirmation")
	}
	fixtureFor(s).source = archivedSource{Finalized: true, Canonical: true, ExecutionOptimistic: new(bool), ExecutionHash: first.Evidence.Header.Hash(), ExecutionNumber: first.Evidence.Header.Number.Uint64(), BeaconRoot: first.Evidence.Light.Data.Finalized.Beacon.Hash()}
	open, sig, err := n.auction().SignOpen(t.Context(), &clock, s, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	second.Execution = append(second.Execution, first.Evidence.Header)
	second.Execution = append(second.Execution, first.Execution...)
	second.Beacon = append(second.Beacon, first.Evidence.Light.Data.Finalized.Beacon)
	second.Beacon = append(second.Beacon, first.Beacon...)
	if err = n.StageHistory(&second); err != nil {
		t.Fatal(err)
	}
	// A cold auction may authenticate the UPDATE for its own candidate.
	// A later auction must still obtain the witness independently.
	clear(n.verified)
	if _, err := n.auction().PreExecuteNormal(t.Context(), &open, 0, &protocol.Quote{BidGwei: 1}); err != nil {
		t.Fatal(err)
	}
	if err = n.cl.Delete(storage.SourceWitnessKey(n.source.parentRoot, open.PublicationPlan)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.auction().ValidateOpen(open); err == nil {
		t.Fatal("a different auction reused the trial UPDATE without its witness")
	}
	_, normative, err := s.Intent(open.Height, protocol.OpenSigning, open.Attempt)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := n.PublicPlan(open.PublicationPlan)
	if err != nil || !bytes.Equal(normative, expected) || len(expected) == 0 {
		t.Fatal("lost normative plan with its auxiliary witness", err)
	}
	clock++
	if _, _, err = n.auction().SignOpen(t.Context(), &clock, s, protocol.FirstAttempt); err == nil {
		t.Fatal("signed history missing but newer anchor substituted")
	}
	alternate := load("1.alternate.history.json")
	if err = n.StageHistory(&alternate); err != nil {
		t.Fatal(err)
	}
	restored, again, err := n.auction().SignOpen(t.Context(), &clock, s, protocol.FirstAttempt)
	if err != nil || restored != open || !bytes.Equal(again, sig) {
		t.Fatal("same-fact witness failed to recover durable signed Open", err)
	}
	secondAnchor, err := l1source.Authenticate(img.SourceAuthority(), second.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	secondRoot, err := img.AnchorRoot(secondAnchor)
	if err != nil {
		t.Fatal(err)
	}
	// Losing a later candidate's proof must not block the older signed result.
	missing := storage.SourceWitnessKey(n.source.parentRoot, secondRoot)
	raw, err := n.cl.Get(missing)
	if err != nil {
		t.Fatal(err)
	}
	if err = n.cl.Delete(missing); err != nil {
		t.Fatal(err)
	}
	record, err := os.ReadFile(filepath.Join(dir, "1.ssz"))
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	if err = n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(database, img)
	if err != nil {
		t.Fatal(err)
	}
	if err = n.cl.Put(missing, raw); err != nil {
		t.Fatal(err)
	}
	if _, err = n.working().planned(secondRoot); err != nil {
		t.Fatal("publishing the older signed plan lost the later authenticated successor", err)
	}
	fixtureFor(s).source = archivedSource{Finalized: true, Canonical: true, ExecutionOptimistic: new(bool), ExecutionHash: secondAnchor.Execution, ExecutionNumber: secondAnchor.Number, BeaconRoot: secondAnchor.Finality}
	clock = testClock(n.head.Time + 1)
	next, _, err := n.auction().SignOpen(t.Context(), &clock, s, protocol.FirstAttempt)
	if err != nil || next.PublicationPlan != secondRoot {
		t.Fatal("next Open did not retain the newest authenticated successor", err)
	}
}

func checkPublicationFees(t *testing.T, n *Node, signer *rolesigner.Signer, parentPrice uint64) {
	t.Helper()
	if n.daPrice() == parentPrice {
		t.Fatal("source fixture needs distinct parent and successor Anchor prices")
	}
	block := n.ExecutionChain().GetBlock(n.Head().ExecutionHash, n.Head().E)
	if block == nil || len(block.Transactions()) == 0 {
		t.Fatal("UPDATE did not execute the origin-reader transaction")
	}
	for _, tx := range block.Transactions() {
		rc, err := metisrpc.ReadReceipt(n.ExecutionChain(), tx.Hash())
		if err != nil || rc == nil || uint64(rc.DAGasPrice) != parentPrice {
			t.Fatalf("UPDATE receipt used wrong parent Anchor price: %+v %v", rc, err)
		}
	}
	view := n.InstalledView()
	projection, err := view.TraceProjection(view.CurrentHeader())
	if want := n.frozenExecution().ParentProjection; err != nil || len(want) == 0 || !bytes.Equal(projection, want) {
		t.Fatalf("estimated parent projection %x, want %x (%v)", projection, want, err)
	}
	pool, err := txpool.New(n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	now := n.Head().Time + 1
	from := fixtureAddress(signer)
	raw := originReader(t, n, signer, 0)
	if _, _, _, err := pool.PendingAccount(from); err != nil {
		t.Fatal(err)
	}
	open, estimate, err := pool.Estimate(t.Context(), view, from, raw, now)
	if err != nil {
		t.Fatal(err)
	}
	want, err := n.open(now, protocol.FirstAttempt)
	if err != nil || open != want.Context() || estimate.DAGasPrice != n.daPrice() {
		t.Fatalf("estimate after UPDATE: open %+v, price %d, want %+v, %d (%v)", open, estimate.DAGasPrice, want, n.daPrice(), err)
	}
	// A warm estimate uses the already opened source and projection.
	key := storage.ReplayKey(n.head.H)
	record, err := n.cl.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = n.cl.Delete(key); err != nil {
		t.Fatal(err)
	}
	again, quote, estimateErr := pool.Estimate(t.Context(), n.InstalledView(), from, raw, now)
	if err = n.cl.Put(key, record); err != nil {
		t.Fatal(err)
	}
	if estimateErr != nil || again != open || quote.Gas != estimate.Gas || quote.Total.Cmp(estimate.Total) != 0 {
		t.Fatalf("warm estimate changed: open %+v, quote %+v (%v)", again, quote, estimateErr)
	}
}

func TestGloasInheritOpen(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../spec/testvectors/gloas-inherit.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		l1source.Evidence
		Authority, Parent, Child, Divergent, Sibling, ConflictingAncestor json.RawMessage
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	authority := filepath.Join(dir, "authority.json")
	evidence := filepath.Join(dir, "evidence.json")
	if err = os.WriteFile(authority, v.Authority, 0600); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(v.Parent, &v.Light); err != nil {
		t.Fatal(err)
	}
	proof, err := json.Marshal(v.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(evidence, proof, 0600); err != nil {
		t.Fatal(err)
	}
	img, err := genesis.Build("../spec/genesis/manifest.json", authority, evidence, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	n := installed(t, dir, img)
	defer func() { _ = n.Close() }()
	var child l1source.History
	child.Evidence.Header = v.Header
	child.Evidence.ExecutionGenesis = v.ExecutionGenesis
	child.Evidence.Bootstrap = v.Bootstrap
	if err = json.Unmarshal(v.Child, &child.Evidence.Light); err != nil {
		t.Fatal(err)
	}
	if err = n.StageHistory(&child); !errors.Is(err, l1source.ErrNotSuccessor) || n.halted {
		t.Fatal("same execution should leave the published anchor intact", err)
	}
	s := validatorSigner(t, t.TempDir(), 1)
	defer func() { _ = s.Close() }()
	parent := img.Anchor()
	fixtureFor(s).source = l1source.ArchivedFacts{parent.Finality: parent}
	clock := testClock(n.head.Time)
	open, _, err := n.auction().SignOpen(t.Context(), &clock, s, protocol.FirstAttempt)
	if err != nil || open.PublicationPlan != n.source.parentRoot || n.source.parent.Finality != parent.Finality {
		t.Fatal("failed to sign INHERIT at the original Beacon root", err)
	}
	observed, err := l1source.Authenticate(img.SourceAuthority(), child.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	root, err := img.AnchorRoot(observed)
	if err != nil {
		t.Fatal(err)
	}
	open.PublicationPlan = root
	if _, err := n.round().ValidateOpen(open); !errors.Is(err, l1source.ErrNotSuccessor) {
		t.Fatal("accepted retained Beacon observation as an UPDATE", err)
	}
	t.Run("conflicting inherited sibling after restart", func(t *testing.T) {
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		n, err = OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		sibling := child
		if err := json.Unmarshal(v.Sibling, &sibling.Evidence.Light); err != nil {
			t.Fatal(err)
		}
		if _, err := sibling.Successor(img.SourceAuthority(), parent); !errors.Is(err, l1source.ErrNotSuccessor) {
			t.Fatal("sibling must independently inherit from the published parent", err)
		}
		// The signed endpoints already conflict at equal slot, regardless of
		// whether the incoming history supplies usable intermediate headers.
		sibling.Beacon = append(sibling.Beacon, sibling.Evidence.Light.Data.Finalized.Beacon)
		if err := n.StageHistory(&sibling); !errors.Is(err, consensus.ErrSafetyHalt) {
			t.Fatal("lost previous finalized observation after restart", err)
		}
	})
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = installed(t, t.TempDir(), img)
	// The divergent endpoint is genuinely signed by the same trusted committee.
	if err = json.Unmarshal(v.Divergent, &child.Evidence.Light); err != nil {
		t.Fatal(err)
	}
	branch, err := json.Marshal([]json.RawMessage{v.ConflictingAncestor})
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(branch, &child.Beacon); err != nil {
		t.Fatal(err)
	}
	if err = n.StageHistory(&child); !errors.Is(err, consensus.ErrSafetyHalt) || n.Head().H != 0 {
		t.Fatal("authenticated fork crossing retained execution failed to halt at the parent", err)
	}

}

func TestTraceProjectionAtSnapshotParent(t *testing.T) {
	t.Parallel()
	history := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, history)
	n := installed(t, t.TempDir(), img)
	defer func() { _ = n.Close() }()
	ctx := t.Context()
	if err := n.ReplayDirectory(ctx, history, 3, nil); err != nil {
		t.Fatal(err)
	}
	first, err := jsonfile.Read[l1source.History](filepath.Join(history, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := first.Successor(img.SourceAuthority(), img.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	// Use the H3 checkpoint as the installed snapshot base. The H4 fixture is
	// the first execution block after it and needs the pending L1 projection.
	n.useBase(&installedBase{Head: n.head, Source: n.source, Native: *n.native, OriginStorageRoot: n.frozen.OriginStorageRoot})
	if err := n.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
	if err := n.ReplayDirectory(ctx, history, 4, nil); err != nil {
		t.Fatal(err)
	}
	block := n.ExecutionChain().GetBlock(n.head.ExecutionHash, n.head.E)
	hash := block.Transactions()[0].Hash()
	var stored common.Hash
	err = n.InstalledView().TraceTransaction(ctx, hash, &tracing.Hooks{OnOpcode: func(_ uint64, op byte, _, _ uint64, scope tracing.OpContext, _ []byte, _ int, _ error) {
		if vm.OpCode(op) == vm.SSTORE {
			stack := scope.StackData()
			stored = stack[len(stack)-2].Bytes32()
		}
	}})
	if err != nil || stored != anchor.State {
		t.Fatalf("first trace after the snapshot base wrote %s, want %s (%v)", stored, anchor.State, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	err = n.InstalledView().TraceTransaction(canceled, hash, &tracing.Hooks{OnOpcode: func(uint64, byte, uint64, uint64, tracing.OpContext, []byte, int, error) {
		cancel()
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("trace canceled during EVM execution: %v", err)
	}
	if n.head.E <= img.Execution.Number+1 || n.source.parentRoot == n.source.applied {
		t.Fatal("expected a pending publication after multiple execution blocks")
	}
	n.useBase(&installedBase{Head: n.head, Source: n.source, Native: *n.native, OriginStorageRoot: n.frozen.OriginStorageRoot})
	got, err := n.readView().TraceProjection(n.GetHeader(n.head.ExecutionHash, n.head.E))
	if err != nil || !bytes.Equal(got, img.ParentProjection(n.source.parent)) {
		t.Fatalf("incorrect pending projection at base: %v", err)
	}
}

func TestReplayDirectoryRequiresRepeatedSource(t *testing.T) {
	dir := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, 2, nil); err != nil {
		t.Fatal(err)
	}
	h2 := n.Head()
	raw, err := os.ReadFile(filepath.Join(dir, "2.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	h3 := filepath.Join(dir, "3.history.json")
	if err := os.Remove(h3); err != nil {
		t.Fatal(err)
	}
	disk, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disk.Close() }()
	b, err := storage.ReadReplayBundle(disk, 3)
	if err != nil || len(b.Source) != 0 {
		t.Fatal("expected only H3 record and execution Witness", err)
	}
	if _, err := n.ReplayBundle(t.Context(), b, nil, nil); !errors.Is(err, storage.ErrPublishedSourceMissing) || n.Head() != h2 || n.Halted() {
		t.Fatal("missing bundle source reused the local H2 UPDATE", err)
	}
	if _, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: b.Record}, nil, nil, nil, nil); !errors.Is(err, storage.ErrPublishedSourceMissing) || n.Head() != h2 || n.Halted() {
		t.Fatal("missing signed source reused the local H2 UPDATE", err)
	}
	if err := n.ReplayDirectory(t.Context(), dir, 3, nil); !errors.Is(err, storage.ErrPublishedSourceMissing) || n.Head() != h2 || n.Halted() {
		t.Fatal("missing H3 proof reused the local H2 UPDATE", err)
	}
	if err := os.WriteFile(h3, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := n.ReplayDirectory(t.Context(), dir, 3, nil); err != nil || n.Head().H != 3 {
		t.Fatal("explicit proof of the same repeated UPDATE was rejected", err)
	}
}

func TestSourceAvailabilityByRequest(t *testing.T) {
	dir := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, 2, nil); err != nil {
		t.Fatal(err)
	}
	key, err := n.cl.Get(storage.ArchiveSourceKey(1))
	if err != nil {
		t.Fatal(err)
	}
	// Install a segmented transport object with a known last part and
	// point the base at a different (otherwise valid) source interval.
	rows := n.cl.NewBatch()
	defer rows.Close()
	testData := make([]byte, storage.WitnessSegmentBytes+3)
	copy(testData[storage.WitnessSegmentBytes:], "end")
	if err := storage.PutWitness(rows, 2, testData); err != nil {
		t.Fatal(err)
	}
	if err := rows.Put(storage.ArchiveSourceKey(2), key); err != nil {
		t.Fatal(err)
	}
	if err := rows.Write(); err != nil {
		t.Fatal(err)
	}
	if _, err := n.ExportSignedReplay(2); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("signed response used the wrong UPDATE proof", err)
	}
	if _, err := n.ExportBundle(2); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("full bundle used the wrong UPDATE proof", err)
	}
	if _, _, err := n.ExportReplayPart(2, 0); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("base used the wrong UPDATE proof", err)
	}
	part, idx, err := n.ExportReplayPart(2, 2)
	if err != nil || idx.Length != uint64(len(testData)) || string(part.Witness) != "end" || len(part.Source) != 0 || len(part.Record) != 0 {
		t.Fatal("independent segment depended on signed or source material", err)
	}
	if _, err := n.Records().InstalledRecord(2); err != nil || n.Halted() {
		t.Fatal("local association damage was treated as an authenticated conflict", err)
	}
	second, err := jsonfile.Read[l1source.History](filepath.Join(dir, "2.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.RestoreHistoryCoverage(2, &second); err == nil {
		t.Fatal("repair replaced a mismatched installed link")
	}
	if got, err := n.cl.Get(storage.ArchiveSourceKey(2)); err != nil || !bytes.Equal(got, key) {
		t.Fatal("inconsistent reference was silently rewritten", err)
	}
	alternate, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.alternate.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	original, err := n.cl.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.RestoreHistoryCoverage(1, &alternate); err != nil {
		t.Fatal("equivalent supplemental proof rejected", err)
	}
	if got, err := n.cl.Get(key); err != nil || !bytes.Equal(got, original) {
		t.Fatal("alternate proof replaced existing native History", err)
	}
	if err := n.cl.Delete(key); err != nil {
		t.Fatal(err)
	}
	if err := n.RestoreHistoryCoverage(1, &alternate); !errors.Is(err, storage.ErrPublishedSourceMissing) {
		t.Fatal("dangling reference treated as an intentional release", err)
	}
	if has, err := n.cl.Has(key); err != nil || has {
		t.Fatal("dangling reference partially repaired", err)
	}
	if got, err := n.cl.Get(storage.ArchiveSourceKey(1)); err != nil || !bytes.Equal(got, key) {
		t.Fatal("dangling reference was overwritten", err)
	}
}

// The archived UPDATE is attested twice by the offline period-zero committee
// from committee-transition.json. Its two finalized headers differ only in
// proposer index. Both descend from Genesis, so the first installed UPDATE
// is the only fact that can establish a conflict.
func TestPenaltyOverlapFinality(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/committee-transition.json")
	if err != nil {
		t.Fatal(err)
	}
	img := committeeImage(t, raw)
	var parent l1source.Evidence
	if err := json.Unmarshal(raw, &parent); err != nil {
		t.Fatal(err)
	}
	dir := archivedSourceDirectory(t)
	proof := func(sibling bool) l1source.History {
		t.Helper()
		h, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
		if err != nil {
			t.Fatal(err)
		}
		h.Evidence.Bootstrap, h.Evidence.Updates = parent.Bootstrap, nil
		d := &h.Evidence.Light.Data
		// committee-fixture.mjs: stateProof([[finalizedIndex, headerRoot(finalized)]])
		// and testSigner(authority).aggregate(attested, 1n).
		clear(d.Branch)
		d.Aggregate.Signers = []byte{255, 255, 255, 255}
		root := "0x947264ac69342f226f1738508fc22b09f97243a1bf2b3d1750f0497ae1edb7fb"
		sig := "88f4225edab7fd3e04a13d0052670585afc024a3dd35f5741c608a301f3f22ff8de38b996b70307a7f3749845f91503801828c753eb0e39cc21cf84e8363f88c2ca03b75add97a3eb7e45ae9a68ec96d93fd2b596d851f64325762d2cd70dce4"
		if sibling {
			d.Finalized.Beacon.ProposerIndex++
			root = "0x75e770ac6d55bb532271704689375f28b6ba8cbf16d3c453b8b17494c478c870"
			sig = "835fc1101949dfcf6b2fdd44e68983cd1039668e1cd393ebca58b3c4f7665a9bb6628acb5eadd4745a4db24036fd48740907a93efe49606c916d33a107f0503565cd190e68e004b7169b79e5406223f993d85c7d539d92254106480766600d5a"
		}
		d.Attested.Beacon.StateRoot = common.HexToHash(root)
		copy(d.Aggregate.Signature[:], common.FromHex(sig))
		return h
	}
	first, sibling := proof(false), proof(true)
	a, err := first.Successor(img.SourceAuthority(), img.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	b, err := sibling.Successor(img.SourceAuthority(), img.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.CompareFinalized(b); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatal("expected conflicting endpoints", err)
	}
	f := newRequestNodes(t, img)
	setResourceSource(f, a)
	if err := f.n.StageHistory(&first); err != nil {
		t.Fatal(err)
	}
	wire, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: []consensus.Offer{malformedResourceOffer(f, []byte{255})}})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.n.Import(t.Context(), wire); err != nil {
		t.Fatal(err)
	}
	bundle, err := f.n.History().ExportBundle(1)
	if err != nil || len(bundle.Source) == 0 {
		t.Fatal("missing UPDATE", err)
	}
	// Import on an independent peer. There must be no live collector or
	// locally staged candidate that could independently expose the conflict.
	for _, mode := range []string{"witness", "local"} {
		t.Run(mode, func(t *testing.T) {
			path := t.TempDir()
			n := installed(t, path, img)
			defer func() {
				if n != nil {
					_ = n.Close()
				}
			}()
			if _, err := n.ReplayBundle(t.Context(), bundle, nil, nil); err != nil {
				t.Fatal(err)
			}
			head := n.Head()
			row, err := n.Records().InstalledReplay(1)
			if err != nil || row.Public().Kind() != protocol.InvalidPayload {
				t.Fatal("missing penalty", err)
			}
			m, err := storage.LoadSignedMaterials(n.cl, row)
			if err != nil {
				t.Fatal(err)
			}
			check := func(record protocol.SignedRecord, src l1source.History) error {
				data, err := json.Marshal(src)
				if err != nil {
					t.Fatal(err)
				}
				in := storage.ReplayBundle{Source: data}
				if mode == "witness" {
					in.Witness = bundle.Witness
				}
				_, err = n.verifyInstalledPenalty(t.Context(), row, record, in)
				return err
			}
			if err := check(m, first); err != nil {
				t.Fatal(err)
			}
			// A valid observation which does not open the claimed plan is
			// insufficient for replay, but presents no finality conflict.
			wrong := m.Record()
			wrong.Open.PublicationPlan[0] ^= 1
			if err := check(protocol.SnapshotSignedRecord(wrong), first); err == nil || err.Error() != "signed source differs from authenticated history" || n.Halted() {
				t.Fatal("ordinary plan mismatch", err)
			}
			bad := sibling
			bad.Evidence.Light.Data.Finalized.Beacon.ProposerIndex++
			if err := check(m, bad); err == nil || n.Halted() {
				t.Fatal("unverified proof", err)
			}
			want, err := json.Marshal(sibling)
			if err != nil {
				t.Fatal(err)
			}
			if err := check(m, sibling); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
				t.Fatal("missed installed UPDATE conflict", err)
			}
			for pass := range 2 {
				if pass > 0 {
					if err := n.Close(); err != nil {
						t.Fatal(err)
					}
					n, err = OpenNode(path, img)
					if err != nil {
						t.Fatal(err)
					}
				}
				got, err := storage.ReadConflictEvidence(n.cl)
				if err != nil || !bytes.Equal(got, want) || n.Head() != head || !n.Halted() || !errors.Is(n.Import(t.Context(), wire), consensus.ErrSafetyHalt) {
					t.Fatal("lost finality evidence or halt", pass, err)
				}
			}
		})
	}
}
