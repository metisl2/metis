//go:build darwin || linux

package replay

import (
	"bytes"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/noderun"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/storage"
)

func TestReplayConflictTransfer(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	testarchive.Extract(t, "../noderun/testdata/settlement-conflict.tar.gz", root)
	img, err := genesis.BuildApproved(filepath.Join(root, "source"), "../../contracts/out")
	check(err)
	records := filepath.Join(root, "history")
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(records, name))
		check(err)
		return b
	}
	m, blobs, err := da.BuildBatch([][]byte{read("1.ssz"), read("2.ssz")}, img.Schedule)
	check(err)
	batch := writeBatch(t, m, blobs)
	history := t.TempDir()
	check(os.WriteFile(filepath.Join(history, "2.history.json"), read("2.conflict.json"), 0600))
	for _, name := range []string{"retry", "observer"} {
		t.Run(name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dst := t.TempDir()
			ctx := t.Context()
			h2, err := Signed(ctx, img, dst, records, "", 2, false, nil)
			check(err)
			offline := func(wantHalt bool) {
				t.Helper()
				err := node.WithOfflineRecords(dst, img, func(chainview.Records) error {
					t.Fatal("delivered offline records despite an interrupted or halted replay")
					return nil
				})
				if err == nil || errors.Is(err, consensus.ErrSafetyHalt) != wantHalt {
					t.Fatalf("offline records, want halt %t, got %v", wantHalt, err)
				}
			}
			check(node.WithOfflineRecords(dst, img, func(r chainview.Records) error {
				_, err := r.InstalledRecord(h2.H)
				return err
			}))
			current, err := storage.ReplayGeneration(dst)
			check(err)
			if current == "" || filepath.Dir(current) != dst {
				t.Fatal("expected a replay generation inside the temporary directory")
			}
			cl := filepath.Join(current, "genesis", "cl")
			manifest, rows, err := readBatch(batch, img.Schedule)
			check(err)
			stage, err := newReplayWorkspace(ctx, dst, img, true, "")
			check(err)
			var out bytes.Buffer
			got := installRecords(ctx, stage.node, history, records, manifest, rows, &out)
			if !errors.Is(got, consensus.ErrSafetyHalt) || !stage.node.Halted() || stage.node.Head() != h2 {
				_ = stage.close()
				t.Fatal("fixture did not authenticate a contradiction at the installed head", got)
			}
			// Make only the installed CL inaccessible during transfer. Keep
			// its original files and lock intact even when tests run as root.
			check(os.Rename(cl, cl+".held"))
			check(os.WriteFile(cl, nil, 0600))
			transfer := stage.close()
			check(os.Remove(cl))
			check(os.Rename(cl+".held", cl))
			if transfer == nil {
				t.Fatal("expected installed CL transfer failure")
			}
			// No consumer may mistake an unavailable staged CL for a clean
			// interruption. Restoring it must permit a byte-exact transfer.
			stagedCL := filepath.Join(stage.dir, "genesis", "cl")
			check(os.Rename(stagedCL, stagedCL+".held"))
			offline(false)
			_, failed := Signed(ctx, img, dst, records, "", 3, true, nil)
			check(os.Rename(stagedCL+".held", stagedCL))
			if failed == nil || errors.Is(failed, consensus.ErrSafetyHalt) {
				t.Fatal("unreadable staged CL must return an I/O error", failed)
			}
			db, err := pebble.New(stagedCL, 16, 16, "", true)
			check(err)
			retained, err := storage.ReadConflictEvidence(db)
			check(errors.Join(err, db.Close()))
			// Offline maintenance (including Prepared release) opens the
			// installed CL directly, without first preparing an observer.
			direct, err := node.OpenNode(dst, img)
			if direct != nil {
				check(direct.Close())
			}
			if !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatal("offline maintenance bypassed a pending halt", err)
			}
			offline(true)
			if name == "observer" {
				cfg := noderun.Config{Network: filepath.Join(root, "source"), Artifacts: "../../contracts/out", Listen: "/ip4/127.0.0.1/udp/0/quic-v1", AdminPort: 8545}
				observer, err := noderun.PrepareObserver(dst, &cfg, false)
				if observer != nil {
					_ = observer.Close()
				}
				if !errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("observer did not reject the pending conflict", err)
				}
			}
			head, retry := Signed(ctx, img, dst, records, "", 3, true, nil)
			offline(true)
			n, err := node.OpenNode(dst, img)
			check(err)
			installed, halted := n.Head(), n.Halted()
			check(n.Close())
			t.Logf("valid retry returned H%d, err=%v; reopened installed H%d, halt=%v", head.H, retry, installed.H, halted)
			if !errors.Is(retry, consensus.ErrSafetyHalt) || !halted || installed != h2 {
				t.Fatal("lost the safety halt on an already installed destination")
			}
			db, err = pebble.New(cl, 16, 16, "", true)
			check(err)
			saved, err := storage.ReadConflictEvidence(db)
			check(errors.Join(err, db.Close()))
			if len(saved) == 0 || !bytes.Equal(saved, retained) {
				t.Fatal("installed evidence does not match the staged conflict")
			}
			t.Logf("reopened installed CL holds %d bytes", len(saved))
		})
	}
}

func TestReplayRegistrationRequiresSync(t *testing.T) {
	// A socket cannot be opened as a file even by a privileged test
	// process. Fail the sync walk inside the copied CL before the rename.
	t.Chdir(t.TempDir())
	dir, err := os.MkdirTemp(".", storage.ReplayGenerationPrefix)
	if err != nil {
		t.Fatal(err)
	}
	cl := filepath.Join(dir, "genesis", "cl")
	if err := os.MkdirAll(cl, 0700); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(cl, "unreadable")
	listener, err := new(net.ListenConfig).Listen(t.Context(), "unix", blocked)
	if err != nil {
		t.Fatal(err)
	}
	w := replayWorkspace{dir: dir, target: "genesis"}
	failed := w.register()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	var fileErr *os.PathError
	if !errors.As(failed, &fileErr) || filepath.Base(fileErr.Path) != "unreadable" {
		t.Fatal("did not sync nested contents", failed)
	}
	if _, err := os.Lstat(storage.ReplayStagingDir); !errors.Is(err, os.ErrNotExist) || w.dir != dir || w.generation != "" {
		t.Fatal("registered an incomplete copy", err)
	}
	if err := os.WriteFile(blocked, []byte("complete"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.register(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(storage.ReplayStagingDir, "genesis", "cl", "unreadable"))
	if err != nil || string(raw) != "complete" || w.generation != dir || w.dir != storage.ReplayStagingDir {
		t.Fatal("missing registered copy", err)
	}
}

// Interrupt a registered workspace while the CL is open. A clean abandoned
// stage must allow retry, while an authenticated halt must survive even if
// the first attempt to register the pending file itself fails.
func TestReplayStageRestart(t *testing.T) {
	const child = "METIS_TEST_REPLAY_DIRECTORY"
	const mode = "METIS_TEST_REPLAY_MODE"
	const evidence = "authenticated conflict in the open staging database"
	img, err := genesis.BuildApproved("../../spec/genesis", "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	if dir := os.Getenv(child); dir != "" {
		stage, err := newReplayWorkspace(t.Context(), dir, img, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if os.Getenv(mode) != "clean" {
			if err := stage.node.HaltSettlement([]byte(evidence)); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatal(err)
			}
		}
		if os.Getenv(mode) == "rename" {
			blocker := filepath.Join(dir, pendingConflict)
			if err := os.WriteFile(blocker, nil, 0600); err != nil {
				t.Fatal(err)
			}
			err := stage.close()
			var link *os.LinkError
			if !errors.As(err, &link) || filepath.Base(link.New) != pendingConflict {
				t.Fatal("expected pending registration failure", err)
			}
			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(73)
	}
	for _, name := range []string{"clean", "halt", "rename"} {
		t.Run(name, func(t *testing.T) {
			dst := t.TempDir()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReplayStageRestart$")
			cmd.Env = append(os.Environ(), child+"="+dst, mode+"="+name)
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 73 {
				t.Fatalf("child failed before interrupt: %v, %s", err, out)
			}
			_, retry := Signed(t.Context(), img, dst, t.TempDir(), "", 0, false, nil)
			_, installed := os.Lstat(filepath.Join(dst, "genesis"))
			if name == "clean" {
				if retry != nil || installed != nil {
					t.Fatal("ordinary interruption prevented retry", retry, installed)
				}
				return
			}
			saved, err := os.ReadFile(filepath.Join(dst, storage.ReplayConflictFile))
			if !errors.Is(retry, consensus.ErrSafetyHalt) || !errors.Is(installed, os.ErrNotExist) || err != nil || string(saved) != evidence {
				t.Fatal("lost halt across interrupted staging", retry, installed, err)
			}
		})
	}
}
