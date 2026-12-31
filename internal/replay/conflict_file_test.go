//go:build darwin || linux

package replay

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/storage"
)

// Only the child test process gets a file-size limit. Its destination
// and staged CL database are both owned by this test.
func TestFreshConflictWriteFailure(t *testing.T) {
	if os.Getenv("METIS_TEST_CONFLICT_LIMIT") == "" {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFreshConflictWriteFailure$", "-test.v")
		child.Env = append(os.Environ(), "METIS_TEST_CONFLICT_LIMIT=1")
		out, err := child.CombinedOutput()
		t.Logf("child output:\n%s", out)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	image, err := genesis.BuildApproved("../../spec/genesis", "../../contracts/out")
	check(err)
	dst := t.TempDir()
	stage, err := newReplayWorkspace(t.Context(), dst, image, false, "")
	check(err)
	evidence := bytes.Repeat([]byte("already authenticated conflict\n"), 300000)
	if err := stage.node.HaltSettlement(evidence); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal(err)
	}
	check(stage.node.Close())
	stage.node = nil
	defer func() { _ = stage.lock.Close() }()
	var old syscall.Rlimit
	check(syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old))
	limited := old
	limited.Cur = 1 << 20
	signal.Ignore(syscall.SIGXFSZ)
	check(syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited))
	copyErr := stage.retainConflict()
	check(syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old))
	if !errors.Is(copyErr, syscall.EFBIG) && !errors.Is(copyErr, io.ErrShortWrite) {
		t.Fatal("did not exercise a truncated write", copyErr)
	}
	db, err := pebble.New(filepath.Join(stage.dir, "genesis", "cl"), 16, 16, "", true)
	check(err)
	saved, err := storage.ReadConflictEvidence(db)
	check(errors.Join(err, db.Close()))
	if !bytes.Equal(saved, evidence) {
		t.Fatal("staged CL evidence changed")
	}
	path := filepath.Join(dst, storage.ReplayConflictFile)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published incomplete evidence", err)
	}
	if err := checkConflict(dst); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("retry skipped the pending conflict", err)
	}
	got, err := os.ReadFile(path)
	check(err)
	if !bytes.Equal(got, evidence) {
		t.Fatal("retried evidence differs from the authenticated bytes")
	}
	if _, err := os.Stat(stage.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pending copy still present after publication", err)
	}
}
