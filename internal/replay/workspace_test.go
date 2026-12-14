package replay

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/noderun"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestUnsignedReplayWorkspace(t *testing.T) {
	f, err := os.Open("../../spec/testvectors/requests/TestMaximumRecoveryRecords.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = z.Close() }()
	var history struct {
		Manifest json.RawMessage
		Steps    []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(z).Decode(&history); err != nil {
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
	defer func() { _ = signed.Close() }()
	records := make([][]byte, len(history.Steps))
	for i, step := range history.Steps {
		records[i] = step.Record
		if err := signed.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
	}
	domain := protocol.BlockIDDomain(image.ConsensusProfile().BlockDomain)
	manifest, blobs, err := da.BuildBatch(records, domain)
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := da.RecoverBatch(manifest, blobs, domain, image.ProfilesAt)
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
	batch := l1sync.BatchPublication{Manifest: manifest, Accepted: checkpoint.VerifiedAccepted{BatchID: id, Head: post, Outbox: outbox}, ID: common.Hash{1}}
	if err := Finalized(t.Context(), io.Discard, image, dst, "", "", false, []l1sync.BatchPublication{batch}, BlobSources{}); err == nil {
		t.Fatal("accepted an unauthenticated publication value")
	}

	for _, wrongPost := range []bool{true, false} {
		stage, err := newReplayWorkspace(t.Context(), dst, image, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if wrongPost {
			before := stage.node.Head()
			substituted := inputs[0]
			substituted.Winner.Bid.SequencerKeyID[0] ^= 1
			err := stage.node.ApplyAcceptedReplay(t.Context(), &substituted)
			if err == nil || !strings.Contains(err.Error(), "bid KeyID differs from parent binding") || stage.node.Head() != before {
				t.Fatalf("unsigned replay accepted a substituted historical key: %v", err)
			}
		} else {
			if err := stage.node.Import(t.Context(), records[0]); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
			if left, through, err := resumeReplay(stage.node, path, []l1sync.BatchPublication{batch}, false); err != nil || len(left) != 1 || through != 0 {
				t.Fatalf("signed prefix could not resume from Genesis: %d, %v", through, err)
			}
			other := inputs[0]
			other.Header.Time++
			if err := applyReplayInput(t.Context(), stage.node, "", 1, &other); err == nil {
				t.Fatal("accepted mismatched installed replay inputs")
			}
		}
		for i := range inputs {
			height := inputs[i].Header.Height
			if err := applyReplayInput(t.Context(), stage.node, "", height, &inputs[i]); err != nil {
				t.Fatal(err)
			}
			want, err := signed.Records().InstalledHeadAt(height)
			if err != nil || stage.node.Head() != want {
				t.Fatalf("unsigned H%d differs from signed replay: %v", height, err)
			}
			header, err := stage.node.Records().SignedHeaderAt(height)
			if i == 0 && !wrongPost {
				if err != nil || header.Header != inputs[i].Header {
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
		_, err = installedReplayEndpoint(stage.node, testBatch)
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
		if err := saveReplayCheckpoint(filepath.Dir(path), path, replayCheckpoint{batch.ID, post}); err != nil {
			t.Fatal(err)
		}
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
	stage, err := newReplayWorkspace(t.Context(), dst, image, true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.close() }()
	at := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
	if left, through, err := resumeReplay(stage.node, at, []l1sync.BatchPublication{batch}, false); err != nil || len(left) != 0 || through != post.H {
		t.Fatalf("replay marker differs after restart: %d, %v", through, err)
	}
	for i := range inputs {
		got, err := stage.node.Records().InstalledReplay(uint64(i + 1))
		if err != nil || got.Header != inputs[i].Header {
			t.Fatalf("unsigned replay record unavailable after restart at H%d: %v", i+1, err)
		}
		hdr, err := signed.Records().SignedHeaderAt(inputs[i].Header.Height)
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
