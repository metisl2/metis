package dabuilder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

// Rebuild the two actual settlements from an independent signed import,
// then offer the same tasks from a node that never had sidecars.
func TestFinalizedNativeFallback(t *testing.T) {
	testFinalizedPreparedReuse(t, false)
}

func testFinalizedPreparedReuse(t *testing.T, approved bool) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the two settlements from tools/da/settlement-ranges.sh")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fixture, err := filepath.Abs(fixture)
	check(err)
	t.Chdir("../..")
	pin := filepath.Join(fixture, "recovery-approval.json")
	t.Setenv("METIS_RECOVERY_APPROVAL", "")
	if approved {
		t.Setenv("METIS_RECOVERY_APPROVAL", pin)
	}
	ctx := t.Context()
	source, history := filepath.Join(fixture, "source"), filepath.Join(fixture, "history")
	route, evidence := filepath.Join(fixture, "route.json"), filepath.Join(fixture, "publication-evidence-next")
	image, err := genesis.BuildApproved(source, "contracts/out")
	check(err)
	target, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(fixture, "next.accepted.json"))
	check(err)
	want, err := jsonfile.Read[protocol.Head](filepath.Join(history, "head.json"))
	check(err)
	original, store, dst := t.TempDir(), t.TempDir(), t.TempDir()
	_, err = replay.Signed(ctx, image, original, history, history, want.H, false, &want)
	check(err)
	signed, err := node.OpenNode(original, image)
	check(err)
	box, err := signed.InstalledOutbox(want)
	check(err)
	deployment, err := jsonfile.Read[checkpoint.AcceptedRoute](route)
	check(err)
	authority := image.SourceAuthority()
	owner := da.SettlementTarget{ChainID: authority.Chain.ChainID.String(), GenesisHash: authority.Genesis, Address: deployment.Address, Instance: deployment.Instance}
	frozen := freezeSignedRanges(t, signed, image, store, owner)
	check(signed.Close())

	pubs, err := publication.VerifyFinalized(ctx, image, route, evidence, want.H, target.AcceptedID, publication.ExactEndpoint)
	check(err)
	if len(pubs) != len(frozen) {
		t.Fatal("expected two authenticated intervals")
	}
	blobs := publicationBlobs(t, image, fixture, pubs, frozen)
	// Never give the unsigned workspace the signed record directory.
	native := t.TempDir()
	for h := uint64(1); h <= want.H; h++ {
		name := strconv.FormatUint(h, 10) + ".history.json"
		raw, err := os.ReadFile(filepath.Join(history, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		check(err)
		check(os.WriteFile(filepath.Join(native, name), raw, 0600))
	}
	var report bytes.Buffer
	if pubs[0].AllowsUnsigned() != approved || pubs[1].AllowsUnsigned() != approved {
		t.Fatal("wrong program approval")
	}
	if _, err := publication.Prefix(image, pubs[1:]); err == nil {
		t.Fatal("skipped first authenticated interval")
	}
	if !approved {
		t.Run("unverified progress", func(t *testing.T) {
			for _, test := range []struct {
				name   string
				target []publication.Settlement
			}{{"lower target", pubs[:1]}, {"stale checkpoint", pubs}} {
				t.Run(test.name, func(t *testing.T) {
					if len(test.target) == len(pubs) {
						data, err := json.Marshal(struct {
							AcceptedID common.Hash
							Head       protocol.Head
						}{common.Hash{1}, want})
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(original, "genesis", "da-replay-checkpoint.json"), data, 0600); err != nil {
							t.Fatal(err)
						}
					}
					var out bytes.Buffer
					err := replay.Finalized(ctx, &out, image, original, history, "", true, test.target, replay.BlobSources{})
					if err == nil {
						t.Fatal("accepted invalid resume")
					}
					var r struct {
						VerifiedThrough uint64
						Gap             json.RawMessage
					}
					if out.Len() != 0 {
						if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.VerifiedThrough != 0 || len(r.Gap) == 0 {
							t.Fatal("reported unverified prefix", out.String(), err)
						}
					}
				})
			}
		})
		t.Run("same state different AcceptedID", func(t *testing.T) {
			checkStoredIdentity(t, image, original, history, deployment, pubs, want)
		})
		if err := replay.Finalized(ctx, &report, image, dst, native, "", false, pubs, blobs); err == nil || !bytes.Contains(report.Bytes(), []byte("SIGNATURE_AUTH_PENDING")) {
			t.Fatal("expected native signature requirement", report.String(), err)
		}
		report.Reset()
		check(replay.Finalized(ctx, &report, image, dst, history, "", false, pubs, blobs))
		restored, err := node.OpenNode(dst, image)
		check(err)
		defer func() { _ = restored.Close() }()
		if restored.Head() != want {
			t.Fatal("signed fallback head")
		}
		if _, err := restored.Records().InstalledRecord(1); err != nil {
			t.Fatal("missing original signature", err)
		}
		return
	}
	t.Run("withdrawal before commit", func(t *testing.T) {
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		var report bytes.Buffer
		if err := replay.Finalized(t.Context(), &report, image, dst, native, "", false, pubs, blobs); err == nil || !bytes.Contains(report.Bytes(), []byte("approval changed")) {
			t.Fatal("stale approval", err, report.String())
		}
		if _, err := os.Lstat(filepath.Join(dst, "genesis")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("published stale generation", err)
		}
	})
	for _, resume := range []bool{false, true} {
		report.Reset()
		check(replay.Finalized(ctx, &report, image, dst, native, "", resume, pubs, blobs))
		var result struct {
			CommonHead       protocol.Head
			VerifiedThrough  uint64
			TargetAcceptedID common.Hash
			Gap              *json.RawMessage
		}
		check(json.Unmarshal(report.Bytes(), &result))
		if result.Gap != nil || result.CommonHead != want || result.TargetAcceptedID != target.AcceptedID || result.VerifiedThrough != want.H {
			t.Fatal("incomplete recovery", report.String())
		}
		verifyPreparedReuse(t, image, dst, store, owner, want, box, frozen, resume)
		if !resume {
			t.Run("duplicate delivery after publication", func(t *testing.T) {
				checkDuplicateDelivery(t, image, dst, original, want)
			})
			extra := t.TempDir()
			check(os.WriteFile(filepath.Join(extra, "2.history.json"), []byte("{}"), 0600))
			report.Reset()
			err := replay.Finalized(ctx, &report, image, dst, extra, "", true, pubs, replay.BlobSources{})
			if err == nil || !bytes.Contains(report.Bytes(), []byte(`"Height":2`)) {
				t.Fatal("unchecked overlap Witness", err, report.String())
			}
			t.Run("snapshot from recovered history", func(t *testing.T) {
				verifyRecoveredSnapshot(t, image, fixture, dst, deployment, pubs, native, blobs, want)
			})
		}
		// Reopening a fully verified target needs no further download.
		blobs = replay.BlobSources{}
	}
	ids := []common.Hash{frozen[0].ID, frozen[1].ID}
	t.Run("offline export", func(t *testing.T) {
		// Re-export without a live settlement RPC or any signed source.
		var summary bytes.Buffer
		opts := ExportOptions{L1Evidence: evidence, AcceptedID: target.AcceptedID, Blobs: filepath.Join(t.TempDir(), "export.blobs"), Transitions: filepath.Join(t.TempDir(), "export.jsonl")}
		if err := ExportInputs(t.Context(), &summary, store, dst, source, route, opts, ids); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Target     da.SettlementTarget
			Post       protocol.Head
			PostOutbox protocol.OutboxCheckpoint
		}
		if err := json.Unmarshal(summary.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Target != owner || result.Post != want || result.PostOutbox != box {
			t.Fatal("offline export differs from signed settlement", result)
		}
		exported, err := os.ReadFile(opts.Blobs)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(exported, bytes.Join([][]byte{frozen[0].blob[:], frozen[1].blob[:]}, nil)) {
			t.Fatal("changed Blob order or contents")
		}
		lines, err := os.ReadFile(opts.Transitions)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Count(lines, []byte{'\n'}) != 5 {
			t.Fatal("incomplete transitions")
		}
	})
	t.Run("withdrawal on restart", func(t *testing.T) {
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		if reopened, err := node.OpenNode(dst, image); err == nil {
			_ = reopened.Close()
			t.Fatal("reopened unsigned records under withdrawn approval")
		}
	})
	t.Run("missing proof page", func(t *testing.T) {
		db, err := pebble.New(filepath.Join(dst, "genesis", "cl"), 16, 16, "", false)
		if err != nil {
			t.Fatal(err)
		}
		it := db.NewIterator([]byte("history-evidence-part/"), nil)
		if !it.Next() {
			t.Fatal("missing stored proof")
		}
		key := bytes.Clone(it.Key())
		it.Release()
		if err := errors.Join(db.Delete(key), db.Close()); err != nil {
			t.Fatal(err)
		}
		if reopened, err := node.OpenNode(dst, image); err == nil {
			_ = reopened.Close()
			t.Fatal("missing original L1 proof accepted")
		}
	})
	t.Logf("Verified H%d/E%d %s, AcceptedID %s, Batches %s and %s", want.H, want.E, want.BlockID, target.AcceptedID, frozen[0].ID, frozen[1].ID)
}

// Model the local trust boundary with the durable identity left by a
// previous rotation. The incoming prefix uses the original L1 openings.
// Change only the historical program, keeping the full anchor identical.
func checkStoredIdentity(t *testing.T, image *genesis.Image, dir, history string, route checkpoint.AcceptedRoute, pubs []publication.Settlement, want protocol.Head) {
	t.Helper()
	other := pubs[0].Accepted
	other.ProofConfigHash[0] ^= 1
	id := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), route.Network[:], route.Instance[:], other.RecordABI())
	if err := other.CheckID(route, id); err != nil || id == pubs[0].AcceptedID {
		t.Fatal("invalid prior identity", err)
	}
	path := filepath.Join(dir, "genesis", "cl")
	db, err := pebble.New(path, 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	key := append([]byte("metis/state-accepted/"), storage.CommitKey(other.H)...)
	if err := errors.Join(db.Put(key, id[:]), db.Close()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := replay.Finalized(t.Context(), &out, image, dir, history, "", true, pubs, replay.BlobSources{}); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("missed identity conflict", err)
	}
	n, err := node.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	_, match, err := n.History().MatchAnchor(other.StateAnchor)
	if err != nil || match != node.AnchorMatched || n.Head() != want || !n.Halted() {
		t.Fatal("expected same anchor and halted original head", err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = pebble.New(path, 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := storage.ReadConflictEvidence(db)
	if err := errors.Join(err, db.Close()); err != nil || !bytes.Contains(raw, []byte(id.Hex())) || !bytes.Contains(raw, []byte(pubs[0].AcceptedID.Hex())) {
		t.Fatal("lost conflict identities", err)
	}
}

func checkDuplicateDelivery(t *testing.T, image *genesis.Image, dir, original string, want protocol.Head) {
	t.Helper()
	src, err := node.OpenNode(original, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	dst, err := node.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()
	for h := uint64(1); h <= want.H; h++ {
		header, err := src.Records().SignedHeaderAt(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.CheckInstalledHeader(header); err != nil {
			t.Fatal(h, err)
		}
		raw, err := src.Records().InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.Import(t.Context(), raw); err != nil || dst.Head() != want || dst.Halted() {
			t.Fatal("duplicate changed unsigned generation", h, err)
		}
		if _, err := dst.Records().InstalledRecord(h); !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
			t.Fatal("duplicate installed signatures", h, err)
		}
	}
}

type frozenRange struct {
	da.Prepared
	blob       kzg4844.Blob
	signatures map[uint64][]byte
}

func freezeSignedRanges(t *testing.T, signed *node.Node, image *genesis.Image, dir string, target da.SettlementTarget) []frozenRange {
	t.Helper()
	a, err := da.OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	installed := signed.Records()
	load := func(_ context.Context, h uint64) ([]byte, error) { return installed.InstalledRecord(h) }
	var frozen []frozenRange
	parent := installed.GenesisHead()
	for _, end := range []uint64{2, 5} {
		policy := da.CollectionPolicy{Through: end, Compress: true, MaxWait: time.Minute}
		p, err := a.Collect(t.Context(), parent, target, image.Schedule, policy, load)
		if err != nil || p.Manifest.EndHeight != end || p.Manifest.BlobCount() != 1 || p.PreparedAt.IsZero() {
			t.Fatal("unexpected frozen range", p, err)
		}
		blob, err := a.Blob(p.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		inputs := make(map[uint64][]byte)
		for h := parent.H + 1; h <= end; h++ {
			inputs[h], err = a.PreparedInput(p.ID, h, da.SignatureInput)
			if err != nil || len(inputs[h]) == 0 {
				t.Fatal("missing original signature", h, err)
			}
		}
		frozen = append(frozen, frozenRange{p, blob, inputs})
		parent, err = installed.InstalledHeadAt(end)
		if err != nil {
			t.Fatal(err)
		}
	}
	return frozen
}

func publicationBlobs(t *testing.T, image *genesis.Image, fixture string, pubs []publication.Settlement, frozen []frozenRange) replay.BlobSources {
	t.Helper()
	responses := map[string][]hexutil.Bytes{}
	authority := image.SourceAuthority()
	for i, name := range []string{"first", "next"} {
		if len(pubs[i].Batches) != 1 {
			t.Fatal("expected one Batch per interval")
		}
		batch := pubs[i].Batches[0]
		b := &frozen[i]
		raw, err := os.ReadFile(filepath.Join(fixture, name+".blobs"))
		if err != nil || !bytes.Equal(raw, b.blob[:]) || b.ID != batch.BatchID || b.Manifest != batch.Manifest || !reflect.DeepEqual(b.BlobVersionedHashes, batch.BlobVersionedHashes) {
			t.Fatal("signed freeze differs from archived publication", name, b.ID, batch.BatchID, err)
		}
		location := batch.BeaconBlobs[0][0]
		slot := (location.Timestamp - authority.BeaconGenesis.Time) / authority.SlotSeconds
		path := "/eth/v1/beacon/blobs/" + strconv.FormatUint(slot, 10)
		data := responses[path]
		for len(data) <= location.Index {
			data = append(data, nil)
		}
		data[location.Index] = raw
		responses[path] = data
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string][]hexutil.Bytes{"data": data})
	}))
	t.Cleanup(server.Close)
	return replay.BlobSources{Beacon: []l1source.Reference{{BeaconURL: server.URL}}}
}

// Derive an H2 seed on every run from the unsigned node and the original
// Registry opening. This also covers a deployment with no saved snapshot.
func verifyRecoveredSnapshot(t *testing.T, image *genesis.Image, fixture, dst string, route checkpoint.AcceptedRoute, pubs []publication.Settlement, native string, blobs replay.BlobSources, want protocol.Head) {
	t.Helper()
	registered, err := jsonfile.Read[struct{ ID common.Hash }](filepath.Join(fixture, "window", "settlement-next.json"))
	if err != nil {
		t.Fatal(err)
	}
	opening, err := publication.ReadNativeOpening(filepath.Join(fixture, "accepted-finality"), pubs[0].AcceptedID, registered.ID)
	if err != nil {
		t.Fatal(err)
	}
	trust := chainsnapshot.Trust{Route: route, RegisteredID: opening.RegisteredID, AcceptedID: opening.AcceptedID, HistoryVersion: opening.Registration.HistoryVersion}
	source, err := node.OpenNode(dst, image)
	if err != nil {
		t.Fatal(err)
	}
	job, err := source.History().PrepareStateRotation(t.Context(), trust, opening.Registration, opening.Target)
	if err != nil {
		t.Fatal("replay the recovered suffix for rotation", err)
	}
	if err := job.Close(); err != nil {
		t.Fatal(err)
	}
	snap, err := source.History().ExportSnapshot(t.Context(), trust, opening.Registration, opening.Target)
	if err := errors.Join(err, source.Close()); err != nil {
		t.Fatal(err)
	}
	base, seed := t.TempDir(), t.TempDir()
	if err := node.InstallSnapshot(base, image, snap, trust); err != nil {
		t.Fatal(err)
	}
	var report bytes.Buffer
	if err := replay.Finalized(t.Context(), &report, image, seed, native, base, false, pubs, blobs); err != nil {
		t.Fatal(err, report.String())
	}
	reopened, err := node.OpenNode(seed, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if reopened.Head() != want || reopened.Records().FirstRecord() != 3 || !reopened.Recovered(5, pubs[1].AcceptedID) {
		t.Fatal("snapshot suffix", report.String())
	}
}

func verifyPreparedReuse(t *testing.T, image *genesis.Image, dst, store string, owner da.SettlementTarget, want protocol.Head, box protocol.OutboxCheckpoint, frozen []frozenRange, resume bool) {
	t.Helper()
	recovered, err := node.OpenNode(dst, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := recovered.Close(); err != nil {
			t.Error(err)
		}
	}()
	got, err := recovered.InstalledOutbox(recovered.Head())
	if err != nil || recovered.Head() != want || got != box || recovered.Halted() {
		t.Fatal("restored Head or Outbox differs", err)
	}
	records := recovered.Records()
	for h := uint64(1); h <= want.H; h++ {
		if _, err := records.InstalledRecord(h); !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
			t.Fatal("expected unsigned source", h, err)
		}
	}
	a, err := da.OpenArchive(store, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	second, online := owner, owner
	second.Instance[0] ^= 1
	online.Instance[0] ^= 2
	targets := []da.SettlementTarget{owner, second, online}
	if resume {
		// Check custody before any new selection can repair a lost link.
		checkTargetCoverage(t, a, image, records, targets, want)
	}
	collectRecoveredHeaders(t, recovered, image, a, online, frozen)
	policy := da.CollectionPolicy{Through: want.H, MaxWait: time.Minute, ReadInstalled: func(_ context.Context, h uint64) ([]byte, error) {
		t.Fatalf("reuse requested a signed record at H%d", h)
		return nil, nil
	}}
	for i := range frozen {
		b := &frozen[i]
		var out bytes.Buffer
		err = buildRange(t.Context(), &out, a, image.Schedule, b.Parent, second, policy, records.InstalledHeadAt, true)
		if err != nil {
			t.Fatal(err)
		}
		var selected da.Prepared
		if err = json.Unmarshal(out.Bytes(), &selected); err != nil || !reflect.DeepEqual(selected, b.Prepared) {
			t.Fatal("changed frozen task", b.ID, err)
		}
		if blob, err := a.Blob(b.ID, 0); err != nil || blob != b.blob {
			t.Fatal("changed Blob", b.ID, err)
		}
		for h, signature := range b.signatures {
			if raw, err := a.PreparedInput(b.ID, h, da.SignatureInput); err != nil || !bytes.Equal(raw, signature) {
				t.Fatal("changed signing material", h, err)
			}
		}
	}
	checkTargetCoverage(t, a, image, records, targets, want)
}

func checkTargetCoverage(t *testing.T, a *da.Archive, image *genesis.Image, records chainview.Records, targets []da.SettlementTarget, want protocol.Head) {
	t.Helper()
	for _, target := range targets {
		end, err := a.CoveredHead(records.GenesisHead(), target, image.Schedule, records.InstalledHeadAt)
		if err != nil || end != want {
			t.Fatal("lost target selection", target, err)
		}
	}
}

// Exercise the online Builder against the reopened CL and EL stores. The
// fixture offers only installed headers, never a substitute signing sidecar.
func collectRecoveredHeaders(t *testing.T, n *node.Node, image *genesis.Image, a *da.Archive, target da.SettlementTarget, frozen []frozenRange) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /committed/{height}", func(w http.ResponseWriter, r *http.Request) {
		h, err := strconv.ParseUint(r.PathValue("height"), 10, 64)
		if err != nil || r.URL.Query().Get("form") != "header" {
			t.Errorf("unexpected request for signed history: %s", r.URL)
			w.WriteHeader(http.StatusGone)
			return
		}
		head, err := n.Records().InstalledHeadAt(h)
		if err != nil {
			t.Error(err)
			http.NotFound(w, r)
			return
		}
		result, err := n.InstalledResultHeader(h)
		if err != nil {
			t.Error(err)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(struct {
			Head            protocol.Head
			ResultHeader    protocol.ResultHeader
			ExecutionHeader *types.Header
		}{head, result, n.GetHeaderByHash(head.ExecutionHash)})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	src := commitSource{url: server.URL, schedule: image.Schedule}
	accepted := n.Records().GenesisHead()
	route := func(context.Context) (da.SettlementTarget, protocol.Head, error) { return target, accepted, nil }
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for _, b := range frozen {
		if err := collectWhileCurrent(ctx, a, src, time.Minute, b.Parent, target, accepted, route); err != nil {
			t.Fatal(err)
		}
	}
}
