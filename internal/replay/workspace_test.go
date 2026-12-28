package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	pebblev2 "github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/noderun"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func signedRecoveryHistory(t *testing.T) (*genesis.Image, *node.Node, [][]byte, string) {
	t.Helper()
	f, err := os.Open("../../spec/testvectors/requests/TestMaximumRecoveryRecords.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var history struct {
		Manifest json.RawMessage
		Steps    []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(f).Decode(&history); err != nil {
		t.Fatal(err)
	}
	network := t.TempDir()
	manifestPath := filepath.Join(network, "manifest.json")
	if err = os.WriteFile(manifestPath, history.Manifest, 0600); err != nil {
		t.Fatal(err)
	}
	image := testgenesis.FreshPackageFrom(t, manifestPath, "../../spec/genesis", "../../contracts/out")
	source := t.TempDir()
	if err := image.Install(source); err != nil {
		t.Fatal(err)
	}
	signed, err := node.OpenNode(source, image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = signed.Close() })
	records := make([][]byte, len(history.Steps))
	for i, step := range history.Steps {
		records[i] = step.Record
		if err := signed.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
	}
	return image, signed, records, network
}
func TestUnsignedReplayWorkspace(t *testing.T) {
	image, signed, records, network := signedRecoveryHistory(t)
	schedule := image.Schedule
	manifest, blobs, err := da.BuildBatch(records, schedule, image.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := da.RecoverBatch(manifest, blobs, schedule, image.GenesisAnchorRoot())
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	id, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	post := signed.Head()
	outbox, err := signed.InstalledOutbox(post)
	if err != nil {
		t.Fatal(err)
	}
	commitment, _ := da.BatchCommitment([]common.Hash{id})
	batch := publication.Settlement{
		AcceptedID: common.Hash{1},
		Accepted:   checkpoint.VerifiedAccepted{BatchCommitment: commitment, StateAnchor: post.Anchor(outbox)},
		Batches:    []publication.Batch{{BatchID: id, Manifest: manifest}},
	}
	if err := Finalized(t.Context(), io.Discard, image, dst, "", "", false, []publication.Settlement{batch}, BlobSources{}); err == nil {
		t.Fatal("accepted an unauthenticated publication value")
	}

	checkRecords := func(stage *replayWorkspace) {
		t.Helper()
		at := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
		if left, through, err := resumeReplay(stage.node, at, []publication.Settlement{batch}, false); err != nil || len(left) != 0 || through != post.H {
			t.Fatalf("replay marker differs after restart: %d, %v", through, err)
		}
		for i := range inputs {
			got, err := stage.node.Records().InstalledReplay(uint64(i + 1))
			if err != nil || got.Public().Header() != inputs[i].Header() {
				t.Fatalf("replay record unavailable at H%d: %v", i+1, err)
			}
			hdr, err := signed.Records().SignedHeaderAt(inputs[i].Header().Height)
			if err != nil {
				t.Fatal(err)
			}
			if err := stage.node.CheckInstalledHeader(hdr); err != nil {
				t.Fatalf("matching peer header rejected at H%d: %v", i+1, err)
			}
			if err := stage.node.Import(t.Context(), records[i]); err != nil {
				t.Fatalf("matching peer record rejected at H%d: %v", i+1, err)
			}
		}
	}
	for _, wrongPost := range []bool{true, false} {
		stage, err := newReplayWorkspace(t.Context(), dst, image, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if wrongPost {
			before := stage.node.Head()
			changed, err := protocol.DecodeRecord(records[0])
			if err != nil {
				t.Fatal(err)
			}
			changed.Winner.Bid.SequencerKeyID[0] ^= 1
			changed.Selection, err = changed.Open.SelectBid(&changed.Winner.Bid, changed.Selection.SignedTime)
			if err != nil {
				t.Fatal(err)
			}
			changed.Header.BodyRoot, err = changed.BodyRoot()
			if err != nil {
				t.Fatal(err)
			}
			substituted, err := changed.NativeReplay()
			if err != nil {
				t.Fatal(err)
			}
			err = stage.node.ApplyAcceptedReplay(t.Context(), &substituted)
			if err == nil || !strings.Contains(err.Error(), "bid KeyID differs from parent binding") || stage.node.Head() != before {
				t.Fatalf("unsigned replay accepted a substituted historical key: %v", err)
			}
		} else {
			if err := stage.node.Import(t.Context(), records[0]); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
			if left, through, err := resumeReplay(stage.node, path, []publication.Settlement{batch}, false); err != nil || len(left) != 1 || through != 0 {
				t.Fatalf("signed prefix could not resume from Genesis: %d, %v", through, err)
			}
			changed, err := protocol.DecodeRecord(records[0])
			if err != nil {
				t.Fatal(err)
			}
			changed.Header.Time++
			other, err := changed.PublicReplay()
			if err != nil {
				t.Fatal(err)
			}
			err = settled.Apply(t.Context(), stage.node, "", &da.ReplayEntry{PublicReplay: other}, nil, batch.AcceptedID)
			conflict, ok := errors.AsType[*settled.Conflict](err)
			if !ok || conflict.PublishedHeader == nil || *conflict.PublishedHeader != other.Header() || stage.node.Halted() {
				t.Fatal("unverified overlap must be rejected without halting")
			}
			changed.Header.Time--
			changed.OriginalInput = append([]byte{1}, changed.OriginalInput...)
			_, err = changed.PublicReplay()
			if _, ok := errors.AsType[*settled.Conflict](err); ok || err == nil || stage.node.Halted() {
				t.Fatal("damaged input with an unchanged header is not a conflicting block")
			}
		}
		for i := range inputs {
			height := inputs[i].Header().Height
			input := inputs[i]
			if input.Kind() == protocol.InvalidPayload {
				if err := settled.Apply(t.Context(), stage.node, "", &da.ReplayEntry{PublicReplay: input}, nil, batch.AcceptedID); !errors.Is(err, protocol.ErrMissingCandidate) || stage.node.Head().H != height-1 {
					t.Fatal("unauthenticated carrier advanced a penalty", height, err)
				}
				native, err := protocol.DecodeRecord(records[i])
				if err != nil {
					t.Fatal(err)
				}
				full, err := input.OpenNative(native.OriginalInput)
				if err == nil {
					err = stage.node.ApplyAcceptedReplay(t.Context(), &full)
				}
				if err != nil {
					t.Fatal(err)
				}
			} else if err := settled.Apply(t.Context(), stage.node, "", &da.ReplayEntry{PublicReplay: input}, nil, batch.AcceptedID); err != nil {
				t.Fatal(err)
			}
			want, err := signed.Records().InstalledHeadAt(height)
			if err != nil || stage.node.Head() != want {
				t.Fatalf("unsigned H%d differs from signed replay: %v", height, err)
			}
			header, err := stage.node.Records().SignedHeaderAt(height)
			if i == 0 && !wrongPost {
				if err != nil || header.Header != inputs[i].Header() {
					t.Fatalf("original signed header unavailable: %v", err)
				}
			} else if !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
				t.Fatalf("reported a synthetic signed header: %v", err)
			}
		}
		first, err := stage.node.Records().FirstSignedRecord()
		if err != nil || wrongPost && first != 0 || !wrongPost && first != 1 {
			t.Fatalf("signed history reported the wrong boundary: %d, %v", first, err)
		}
		testBatch := batch
		if wrongPost {
			testBatch.Accepted.ExecutionRoot[0] ^= 1
		}
		_, err = settled.Endpoint(stage.node, testBatch)
		if wrongPost {
			if err == nil {
				t.Fatal("accepted mismatched post anchor")
			}
			if err := stage.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dst, "genesis")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rejected replay published state: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
		if err := saveReplayCheckpoint(filepath.Dir(path), path, replayCheckpoint{batch.AcceptedID, post}); err != nil {
			t.Fatal(err)
		}
		checkRecords(stage)
		if err := stage.publish(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := stage.close(); err != nil {
			t.Fatal(err)
		}
	}
	cfg := noderun.Config{Network: network, Artifacts: "../../contracts/out", Listen: "/ip4/127.0.0.1/udp/0/quic-v1", AdminPort: 8545}
	observer, err := noderun.PrepareObserver(dst, &cfg, false)
	if err != nil {
		t.Fatalf("could not start observer from the replay workspace: %v", err)
	}
	if err := observer.Close(); err != nil {
		t.Fatal(err)
	}
	if stage, err := newReplayWorkspace(t.Context(), dst, image, true, ""); err == nil {
		_ = stage.close()
		t.Fatal("a replay cursor without settlement evidence authorized an unsigned range")
	} else if !strings.Contains(err.Error(), "restore height 2") {
		t.Fatal(err)
	}
	// A genuine signed installation with the same cursor can resume.
	dst = t.TempDir()
	control, err := newReplayWorkspace(t.Context(), dst, image, false, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.close() }()
	for _, r := range records {
		if err := control.node.Import(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	at := filepath.Join(control.dir, "genesis", replayCheckpointFile)
	if err := saveReplayCheckpoint(filepath.Dir(at), at, replayCheckpoint{batch.AcceptedID, post}); err != nil {
		t.Fatal(err)
	}
	if err := control.publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := control.close(); err != nil {
		t.Fatal(err)
	}
	stage, err := newReplayWorkspace(t.Context(), dst, image, true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.close() }()
	checkRecords(stage)
}

// A settlement of three Batches has one Accepted endpoint, at the end of the
// last Batch. The replay must bind the Batches before it and must not record
// any of their ends as a verified endpoint.
func TestReplaySettlementOfSeveralBatches(t *testing.T) {
	image, signed, records, _ := signedRecoveryHistory(t)
	if len(records) != 6 {
		t.Fatalf("test history has %d records", len(records))
	}
	// H1 is settled alone. H2, H3-H4 and H5-H6 are settled together.
	authority := image.SourceAuthority()
	if authority.SlotSeconds == 0 {
		t.Fatal("test network has no slot time")
	}
	schedule := image.Schedule
	var batches []publication.Batch
	served := make(map[string][]hexutil.Bytes)
	for i, bounds := range [][2]int{{0, 1}, {1, 2}, {2, 4}, {4, 6}} {
		manifest, blobs, err := da.BuildBatch(records[bounds[0]:bounds[1]], schedule, image.GenesisAnchorRoot(), nil)
		if err != nil {
			t.Fatal(err)
		}
		id, err := manifest.ID()
		if err != nil {
			t.Fatal(err)
		}
		hashes, err := da.BlobHashes(blobs)
		if err != nil {
			t.Fatal(err)
		}
		// Each Batch has its own Beacon slot, so a Batch can only be
		// recovered from its own publication.
		slot := uint64(i + 1)
		locations := make([][]publication.BeaconBlobLocation, len(blobs))
		path := fmt.Sprintf("/eth/v1/beacon/blobs/%d", slot)
		for j := range blobs {
			locations[j] = []publication.BeaconBlobLocation{{Timestamp: authority.BeaconGenesis.Time + slot*authority.SlotSeconds, Index: j}}
			served[path] = append(served[path], blobs[j][:])
		}
		batches = append(batches, publication.Batch{BatchID: id, Manifest: manifest, BlobVersionedHashes: hashes, BeaconBlobs: locations})
	}
	var withheld atomic.Value
	withheld.Store("")
	beacon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blobs, ok := served[r.URL.Path]
		if !ok || withheld.Load() == r.URL.Path {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string][]hexutil.Bytes{"data": blobs})
	}))
	defer beacon.Close()
	sources := BlobSources{Beacon: []l1source.Reference{{BeaconURL: beacon.URL}}}
	installed := func(h uint64) protocol.Head {
		t.Helper()
		head, err := signed.Records().InstalledHeadAt(h)
		if err != nil {
			t.Fatal(err)
		}
		return head
	}
	accepted := func(h uint64, batch common.Hash) checkpoint.VerifiedAccepted {
		t.Helper()
		head := installed(h)
		outbox, err := signed.InstalledOutbox(head)
		if err != nil {
			t.Fatal(err)
		}
		return checkpoint.VerifiedAccepted{BatchCommitment: batch, StateAnchor: head.Anchor(outbox)}
	}
	one, _ := da.BatchCommitment([]common.Hash{batches[0].BatchID})
	many, _ := da.BatchCommitment([]common.Hash{batches[1].BatchID, batches[2].BatchID, batches[3].BatchID})
	first := publication.Settlement{AcceptedID: common.Hash{1}, Accepted: accepted(1, one), Batches: batches[:1]}
	// The Batch commitment of several Batches is a fold that names no Batch.
	second := publication.Settlement{AcceptedID: common.Hash{2}, Accepted: accepted(6, many), Batches: batches[1:]}
	settlements := []publication.Settlement{first, second}

	stage, err := newReplayWorkspace(t.Context(), t.TempDir(), image, false, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.close() }()
	n := stage.node
	cursor := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
	// The cursor must stay at the first settlement until the second one is
	// completely replayed and matches its Accepted endpoint.
	wantCursorAtFirst := func() {
		t.Helper()
		saved, err := jsonfile.Read[replayCheckpoint](cursor)
		if err != nil || saved != (replayCheckpoint{first.AcceptedID, installed(1)}) {
			t.Fatalf("cursor left the last settlement boundary: %+v, %v", saved, err)
		}
		left, through, err := resumeReplay(n, cursor, settlements, false)
		if err != nil || len(left) != 1 || left[0].AcceptedID != second.AcceptedID || through != 1 {
			t.Fatalf("resume does not restart the unfinished settlement: %d left, H%d, %v", len(left), through, err)
		}
	}
	if head, gap := replayToCheckpoint(t.Context(), image, n, "", cursor, first, sources); gap != nil || head != installed(1) {
		t.Fatalf("single-Batch settlement: %v", gap)
	}
	wantCursorAtFirst()

	// The run stops after two of the three Batches.
	withheld.Store("/eth/v1/beacon/blobs/4")
	_, gap := replayToCheckpoint(t.Context(), image, n, "", cursor, second, sources)
	if gap == nil || gap.BatchID != batches[3].BatchID || gap.BlobIndex == nil || n.Head() != installed(4) {
		t.Fatalf("expected a gap at the last Batch's own Blob with H4 installed: %v, H%d", gap, n.Head().H)
	}
	withheld.Store("")
	wantCursorAtFirst()
	// A cursor at the end of a Batch inside the settlement is not an Accepted
	// endpoint, whatever AcceptedID it claims.
	interior := filepath.Join(t.TempDir(), replayCheckpointFile)
	if err := saveReplayCheckpoint(filepath.Dir(interior), interior, replayCheckpoint{second.AcceptedID, installed(4)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resumeReplay(n, interior, settlements, false); err == nil {
		t.Fatal("resumed from the end of an interior Batch")
	}
	if err := saveReplayCheckpoint(filepath.Dir(interior), interior, replayCheckpoint{second.AcceptedID, installed(1)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resumeReplay(n, interior, settlements, false); err == nil || n.Halted() {
		t.Fatal("a wrong cursor ID alone must fail without a halt")
	}

	// The synthetic Accepted above has no approved program. Even after the
	// last Blob arrives, the private H6 decision requires native execution.
	_, gap = replayToCheckpoint(t.Context(), image, n, "", cursor, second, sources)
	if gap == nil || gap.Height != 6 || !errors.Is(gap.Cause, protocol.ErrMissingCandidate) || n.Head() != installed(5) {
		t.Fatal("missing H6 native decision", gap)
	}
	wantCursorAtFirst()
	if err := n.Import(t.Context(), records[5]); err != nil {
		t.Fatal(err)
	}
	with := func(change func(*publication.Settlement)) publication.Settlement {
		changed := second
		changed.Batches = append([]publication.Batch(nil), second.Batches...)
		change(&changed)
		return changed
	}
	for _, test := range []struct {
		name       string
		settlement publication.Settlement
		batch      common.Hash
		reason     string
	}{
		{"no Batch", with(func(s *publication.Settlement) { s.Batches = nil }), common.Hash{}, "settlement names no Batch"},
		{"reordered", with(func(s *publication.Settlement) { s.Batches[1], s.Batches[2] = s.Batches[2], s.Batches[1] }),
			batches[3].BatchID, "settlement Batches are not contiguous"},
		{"missing interior Batch", with(func(s *publication.Settlement) { s.Batches = []publication.Batch{batches[1], batches[3]} }),
			batches[3].BatchID, "settlement Batches are not contiguous"},
		{"interior Manifest names another last block", with(func(s *publication.Settlement) { s.Batches[1].Manifest.LastBlockID[0] ^= 1 }),
			batches[3].BatchID, "settlement Batches are not contiguous"},
		{"interior Batches linked on another block", with(func(s *publication.Settlement) {
			s.Batches[1].Manifest.LastBlockID[0] ^= 1
			s.Batches[2].Manifest.ParentBlockID[0] ^= 1
		}), batches[2].BatchID, ""},
		{"missing last Batch", with(func(s *publication.Settlement) { s.Batches = s.Batches[:2] }),
			batches[2].BatchID, "last Batch does not end at the Accepted height"},
		{"commitment differs from Accepted", with(func(s *publication.Settlement) { s.Accepted.BatchCommitment[0] ^= 1 }), batches[3].BatchID, "Batch commitment"},
		{"endpoint differs from Accepted", with(func(s *publication.Settlement) { s.Accepted.ExecutionRoot[0] ^= 1 }),
			batches[3].BatchID, "replayed endpoint differs from Accepted"},
		{"Outbox differs from Accepted", with(func(s *publication.Settlement) { s.Accepted.Outbox.Count++ }),
			batches[3].BatchID, "replayed endpoint differs from Accepted"},
	} {
		_, gap := replayToCheckpoint(t.Context(), image, n, "", cursor, test.settlement, sources)
		if gap == nil || gap.BatchID != test.batch || !strings.Contains(gap.Cause.Error(), test.reason) || n.Halted() {
			t.Fatalf("%s: %v", test.name, gap)
		}
		conflict, ok := errors.AsType[*settled.Conflict](gap)
		if ok != (test.settlement.Accepted.StateAnchor != second.Accepted.StateAnchor) {
			t.Fatalf("%s: wrong conflict classification: %v", test.name, gap)
		}
		if ok && (conflict.InstalledHead == nil || *conflict.InstalledHead != installed(6) ||
			(test.settlement.Accepted.Outbox != second.Accepted.Outbox && (conflict.InstalledOutbox == nil || *conflict.InstalledOutbox != second.Accepted.Outbox))) {
			t.Fatalf("%s: missing local endpoint evidence", test.name)
		}
		wantCursorAtFirst()
	}

	head, gap := replayToCheckpoint(t.Context(), image, n, "", cursor, second, sources)
	if gap != nil || head != installed(6) || n.Head() != signed.Head() {
		t.Fatalf("three-Batch settlement: %v", gap)
	}
	saved, err := jsonfile.Read[replayCheckpoint](cursor)
	if err != nil || saved != (replayCheckpoint{second.AcceptedID, installed(6)}) {
		t.Fatalf("cursor after the settlement: %+v, %v", saved, err)
	}
	if left, through, err := resumeReplay(n, cursor, settlements, false); err != nil || len(left) != 0 || through != 6 {
		t.Fatalf("resume at the settlement boundary: %d left, H%d, %v", len(left), through, err)
	}
}

func TestReplayWorkspaceRetainsHalt(t *testing.T) {
	image, err := genesis.BuildApproved("../../spec/genesis", "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	for _, prior := range []bool{false, true} {
		name := "fresh"
		if prior {
			name = "installed"
		}
		t.Run(name, func(t *testing.T) {
			dst := t.TempDir()
			stage, err := newReplayWorkspace(t.Context(), dst, image, false, "")
			if err != nil {
				t.Fatal(err)
			}
			head := stage.node.Head()
			if prior {
				if err := stage.publish(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := stage.close(); err != nil {
					t.Fatal(err)
				}
				stage, err = newReplayWorkspace(t.Context(), dst, image, true, "")
				if err != nil {
					t.Fatal(err)
				}
			}
			evidence := []byte("conflict already authenticated by the caller")
			if err := stage.node.HaltSettlement(evidence); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatal(err)
			}
			if err := stage.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := newReplayWorkspace(t.Context(), dst, image, true, ""); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatalf("reopened workspace ignored a halt: %v", err)
			}
			if !prior {
				data, err := os.ReadFile(filepath.Join(dst, storage.ReplayConflictFile))
				if err != nil || string(data) != string(evidence) {
					t.Fatalf("fresh destination lost evidence: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dst, "genesis")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("halt published staged Genesis: %v", err)
				}
				return
			}
			reopened, err := node.OpenNode(dst, image)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			if !reopened.Halted() || reopened.Head() != head {
				t.Fatal("halt or previous Common Head was lost")
			}
		})
	}
}

func TestReplayWorkspaceRequiresClosedGeneration(t *testing.T) {
	const lockProbe = "METIS_TEST_REPLAY_LOCK_DIR"
	if dir := os.Getenv(lockProbe); dir != "" {
		lock, err := pebblev2.LockDirectory(filepath.Join(dir, "genesis", "cl"), vfs.Default)
		if lock != nil {
			_ = lock.Close()
		}
		if !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EACCES) {
			t.Fatalf("expected the OS to reject locking the installed database: %v", err)
		}
		return
	}
	image, err := genesis.BuildApproved("../../spec/genesis", "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	stage, err := newReplayWorkspace(t.Context(), dst, image, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(stage.publish(t.Context()), stage.close()); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(dst, image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if n != nil {
			_ = n.Close()
		}
	})
	stage, err = newReplayWorkspace(t.Context(), dst, image, true, "")
	if stage != nil {
		_ = stage.close()
	}
	if err == nil || !strings.Contains(err.Error(), "lock installed replay generation") {
		t.Fatalf("resumed while another operation owned the installed consensus database: %v", err)
	}
	stage, err = newReplayWorkspace(t.Context(), t.TempDir(), image, false, dst)
	if stage != nil {
		_ = stage.close()
	}
	if err == nil || !strings.Contains(err.Error(), "lock snapshot seed consensus database") {
		t.Fatalf("copied a snapshot seed while its consensus database was in use: %v", err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = nil
	stage, err = newReplayWorkspace(t.Context(), dst, image, true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.close() }()
	if conflicting, err := node.OpenNode(dst, image); err == nil {
		_ = conflicting.Close()
		t.Fatal("opened the installed generation while the replay workspace owned it")
	}
	probe := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReplayWorkspaceRequiresClosedGeneration$")
	probe.Env = append(os.Environ(), lockProbe+"="+dst)
	if output, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("checking the installed generation lock from another process: %v\n%s", err, output)
	}
}
