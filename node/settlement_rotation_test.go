package node

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Isolate the post-rotation projection from snapshot production. H2 is a
// consensus-only block and shares its execution header with H1.
func TestRetainedFinalityProjection(t *testing.T) {
	t.Parallel()
	source := archivedSourceDirectory(t)
	dir := t.TempDir()
	image := testgenesis.ApprovedFrom(t, source)
	n := installed(t, dir, image)
	defer func() { _ = n.Close() }()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(n.ReplayDirectory(t.Context(), source, 4, nil))
	tip := n.Head()
	head, err := n.Records().InstalledHeadAt(2)
	check(err)
	box, err := n.InstalledOutbox(head)
	check(err)
	f := protocol.FinalizedRange{ID: common.Hash{1}, Head: head.BlockAnchor(), Outbox: &box}
	facts := protocol.SettlementFacts{
		Network: image.NetworkInstanceID(), Genesis: image.Commitments.GenesisBlockID, Instance: common.Hash{2},
		Finalized: &f.Head, FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f},
	}
	n.base = &installedBase{Head: tip}
	n.base.Trust.Route.Instance = facts.Instance
	n.base.Trust.AcceptedID = common.Hash{3}
	check(n.publishInstalledView())
	sidecarKey := storage.SignatureSidecarKey(2)
	sidecar, err := n.cl.Get(sidecarKey)
	check(err)
	check(n.cl.Delete(sidecarKey))

	// A changed header and matching Commit are still only local candidates.
	// With no independent source, they cannot authorize a halt.
	r, err := n.rawRecords().InstalledReplay(2)
	check(err)
	r.Header.Time++
	root, err := protocol.HashTreeRoot(&r.Header)
	check(err)
	id := common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
	raw, err := protocol.MarshalSSZ(&r)
	check(err)
	withoutSettlementReplay(t, n, 2, func() {
		check(n.cl.Put(storage.ReplayKey(2), raw))
		check(n.cl.Put(storage.CommitKey(2), id[:]))
		if err := n.PublishSettlement(facts); err == nil || errors.Is(err, consensus.ErrSafetyHalt) || n.Halted() || n.Head() != tip {
			t.Fatal("unverified block and commit established a conflict", err)
		}
		if stored, err := storage.HasConflictEvidence(n.cl); err != nil || stored {
			t.Fatal("stored a conflict on damaged history", err)
		}
		check(n.cl.Put(storage.CommitKey(2), head.BlockID[:]))
	})
	if _, err := n.Records().InstalledHeadAt(2); err == nil {
		t.Fatal("local Commit authorized a retained head")
	}
	// L1 authenticates precisely the endpoint, including its Outbox. It
	// cannot authorize replay of this block or imply any intermediate head.
	withoutSettlementReplay(t, n, 1, func() {
		check(n.PublishSettlement(facts))
		got, err := n.Records().InstalledHeadAt(2)
		if err != nil || got != head {
			t.Fatal("lost independently verified H2", got, err)
		}
		if _, err := n.Records().InstalledReplay(2); err == nil {
			t.Fatal("finality supplied replay authority")
		}
		if _, err := n.Records().InstalledHeadAt(1); err == nil {
			t.Fatal("H2 supplied the missing H1")
		}
	})
	// A second authenticated identity now conflicts even if H2 is missing.
	other := f
	other.ID = common.Hash{4}
	facts.FinalizedRecords = []protocol.FinalizedRange{other}
	facts.FinalizedID = other.ID
	withoutSettlementReplay(t, n, 2, func() {
		if err := n.PublishSettlement(facts); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != tip {
			t.Fatal("missing local replay hid an AcceptedID conflict", err)
		}
	})
	raw, err = storage.ReadConflictEvidence(n.cl)
	check(err)
	var saved struct {
		Prior    endpointIdentity
		Incoming protocol.SettlementFacts
	}
	check(json.Unmarshal(raw, &saved))
	if saved.Prior.ID != f.ID || saved.Incoming.FinalizedID != other.ID {
		t.Fatal("missing conflicting identities")
	}
	check(n.cl.Put(sidecarKey, sidecar))
	check(n.Close())
	reopened, err := OpenNode(dir, image)
	check(err)
	n = reopened
	if !n.Halted() || n.Head() != tip {
		t.Fatal("lost safety halt or changed Common Head")
	}
}

func TestRecoveredIntervalRequiresLocalHistory(t *testing.T) {
	t.Parallel()
	source := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, source))
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), source, 3, nil); err != nil {
		t.Fatal(err)
	}
	end, err := n.Records().InstalledHeadAt(2)
	if err != nil {
		t.Fatal(err)
	}
	box, err := n.InstalledOutbox(end)
	if err != nil {
		t.Fatal(err)
	}
	// Reference the complete ordered pair, including the intermediate Batch.
	r := recoveryRange{start: 1, end: 2, anchor: end.Anchor(box), id: common.Hash{1}}
	for h := r.start; h <= r.end; h++ {
		raw, err := n.Records().InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		m, _, err := da.BuildBatch([][]byte{raw}, n.image.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		r.manifests = append(r.manifests, m)
	}
	n.recovery.intervals = []recoveryRange{r}
	if err := n.CheckRecovered(t.Context(), 2, r.id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := n.CheckRecovered(ctx, 2, r.id); !errors.Is(err, context.Canceled) {
		t.Fatal("cached commitments ignored cancellation", err)
	}
	withoutSettlementReplay(t, n, 1, func() {
		if n.Recovered(2, r.id) || n.Halted() {
			t.Fatal("accepted unavailable history from a descriptor or halted")
		}
	})
	if err := n.CheckRecovered(t.Context(), 2, r.id); err != nil {
		t.Fatal("repaired history blocked by stale failure", err)
	}
	// One independently authenticated interval may contain multiple Batches.
	r.id = common.Hash{2}
	r.manifests[0].AuthListCommitment[0] ^= 1
	n.recovery.intervals = []recoveryRange{r}
	if n.Recovered(2, r.id) || n.Halted() {
		t.Fatal("accepted a mismatched intermediate Batch or halted")
	}
}

func TestSettlementConflictRechecksPublication(t *testing.T) {
	t.Parallel()
	source := archivedSourceDirectory(t)
	native := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, source))
	defer func() { _ = native.Close() }()
	if err := native.ReplayDirectory(t.Context(), source, 3, nil); err != nil {
		t.Fatal(err)
	}
	n := reopenTestRange(t, native, nil)
	tip := n.Head()
	n.base = &installedBase{Head: tip}
	n.base.Trust.Route.Instance = common.Hash{1}
	n.base.Trust.AcceptedID = common.Hash{2}
	if err := n.publishInstalledView(); err != nil {
		t.Fatal(err)
	}
	local, err := native.Records().InstalledHeadAt(2)
	if err != nil {
		t.Fatal(err)
	}
	disputed := local.BlockAnchor()
	disputed.BlockID[0] ^= 1
	facts := protocol.SettlementFacts{
		Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID,
		Instance: n.base.Trust.Route.Instance, Finalized: &disputed, FinalizedID: common.Hash{3},
	}
	facts.FinalizedRecords = []protocol.FinalizedRange{{ID: facts.FinalizedID, Head: disputed, Outbox: new(protocol.OutboxCheckpoint)}}

	// Pause exactly when the local branch starts its proof lookup.
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	writes := n.authentication.writes
	n.authentication.writes = func() uint64 {
		once.Do(func() {
			close(entered)
			<-release
		})
		return writes()
	}
	done := make(chan error, 1)
	go func() { done <- n.PublishSettlement(facts) }()
	select {
	case err := <-done:
		t.Fatal("disputed endpoint skipped authentication", err)
	case <-entered:
	}
	if !n.runtime.coordinator.TryLock() {
		close(release)
		t.Fatal("historical proof lookup held the coordinator", <-done)
	}
	// Another confirmed conflict wins while the proof is outstanding.
	evidence := []byte("independent confirmed conflict")
	halt := n.haltOnConflict(evidence)
	n.runtime.coordinator.Unlock()
	close(release)
	result := <-done
	if !errors.Is(halt, consensus.ErrSafetyHalt) || !errors.Is(result, consensus.ErrSafetyHalt) ||
		!n.History().Halted() || n.Head() != tip || n.History().PublishedSettlement() != nil {
		t.Fatal("stale projection raced an authenticated halt", halt, result)
	}
	if raw, err := storage.ReadConflictEvidence(n.cl); err != nil || string(raw) != string(evidence) {
		t.Fatal("overwrote the earlier halt evidence", err)
	}
}
