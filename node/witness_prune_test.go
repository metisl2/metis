package node

import (
	"errors"
	"testing"

	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/storage"
)

func TestWitnessPruneRequiresRetainedReplay(t *testing.T) {
	t.Parallel()
	src := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, src)
	n := installed(t, t.TempDir(), img)
	defer func() { _ = n.Close() }()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	check(n.ReplayDirectory(ctx, src, 3, nil))
	coverage, err := pruneFixture(t, src, n)
	check(err)
	n.base = &installedBase{Head: n.Head()}
	check(n.publishInstalledView())
	progress, err := n.WitnessPruneProgress()
	check(err)
	cursor := ArchiveCursor{Head: n.Head()}
	progress.Archives[0] = VerifiedArchive{Peer: "east", Cursor: cursor}
	progress.Archives[1] = VerifiedArchive{Cursor: cursor}
	prepare := func() (func() error, error) {
		return n.PrepareVerifiedWitnessPrune(ctx, 1, 2, progress)
	}
	if _, err := prepare(); err == nil {
		t.Fatal("empty second archive authorized Witness pruning")
	}
	progress.Archives[1].Peer = "west"
	progress.Archives[1].Cursor.Head.BlockID[0] ^= 1
	if _, err := prepare(); err == nil {
		t.Fatal("mismatched archive cursor authorized Witness pruning")
	}
	progress.Archives[1].Cursor = cursor
	commit, err := prepare()
	check(err)
	sidecar, err := n.cl.Get(storage.SignatureSidecarKey(1))
	check(err)
	check(n.cl.Delete(storage.SignatureSidecarKey(1)))
	if err := commit(); err == nil {
		t.Fatal("stale authentication authorized Witness pruning")
	}
	if _, err := prepare(); err == nil {
		t.Fatal("archive endpoints authorized an unauthenticated Replay")
	}
	check(n.cl.Put(storage.SignatureSidecarKey(1), sidecar))
	check(n.PruneSignatureBatch(ctx, coverage, 1))
	n.coordinator.VerifyFinality = fixtureObserver
	commit, err = prepare()
	check(err)
	// Withdrawing the injected verifier changes authorization but leaves
	// the local CL generation unchanged.
	n.coordinator.VerifyFinality = nil
	if err := commit(); !errors.Is(err, publication.ErrSignatureAuthPending) {
		t.Fatal("withdrawn observer approval authorized Witness pruning", err)
	}
	p, err := n.WitnessPruneProgress()
	check(err)
	has, err := n.Records().HasWitness(1)
	check(err)
	if p.Through != 0 || !has || n.Halted() {
		t.Fatal("failed Witness pruning advanced the cursor, deleted data or halted the node")
	}
}
