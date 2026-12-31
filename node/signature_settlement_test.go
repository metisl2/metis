package node

import (
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// One Accepted record covers two Batches. Its BatchCommitment commits to both IDs, and
// it authenticates only the endpoint of the second: the manifests are installed,
// recovered and released together, and neither is accepted alone.
func TestFinalizedSettlementOfSeveralBatches(t *testing.T) {
	t.Parallel()
	src := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, src)
	path := t.TempDir()
	n := installed(t, path, img)
	defer func() {
		if n != nil {
			_ = n.Close()
		}
	}()
	if err := n.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	records := n.Records()
	manifest := func(h uint64) da.BatchManifest {
		raw, err := records.InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		m, _, err := da.BuildBatch([][]byte{raw}, n.image.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first, second := manifest(1), manifest(2)
	settled := da.SettledManifests{first, second}
	id, err := settled.ID()
	if err != nil {
		t.Fatal(err)
	}
	firstID, _ := first.ID()
	secondID, _ := second.ID()
	if want, _ := da.BatchCommitment([]common.Hash{firstID, secondID}); id != want || id == firstID || id == secondID {
		t.Fatal("settlement BatchCommitment is not the commitment to both Batches")
	}
	head, err := records.InstalledHeadAt(2)
	if err != nil {
		t.Fatal(err)
	}
	box, err := n.InstalledOutbox(head)
	if err != nil {
		t.Fatal(err)
	}
	f := protocol.FinalizedRange{Head: head.BlockAnchor(), ID: common.Hash{1}, BatchCommitment: id, RegisteredID: common.Hash{2}, HistoryVersion: 1, Outbox: &box}
	view := protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}
	if err := n.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}

	pair := []da.RecoveryArchive{{FailureDomain: "east", Root: t.TempDir()}, {FailureDomain: "west", Root: t.TempDir()}}
	recovered := func(s ...da.BatchManifest) func(da.RecoveryArchive) (da.SettledManifests, error) {
		return func(da.RecoveryArchive) (da.SettledManifests, error) { return s, nil }
	}
	for name, s := range map[string]da.SettledManifests{"none": nil, "first only": {first}, "second only": {second}, "reversed": {second, first}} {
		if _, err := da.VerifyRecoveryPair(pair, f, recovered(s...)); err == nil {
			t.Fatal("archive coverage issued for", name)
		}
		if err := n.InstallFinalizedRange(ctx, s, nil, false); err == nil {
			t.Fatal("finalized range installed for", name)
		}
		// Preparation compares the manifests with history; its commit finds the record.
		if attach, err := n.PrepareFinalizedHistory(ctx, s); err == nil && attach() == nil {
			t.Fatal("finalized history attached for", name)
		}
	}
	calls := 0
	if _, err := da.VerifyRecoveryPair(pair, f, func(da.RecoveryArchive) (da.SettledManifests, error) {
		calls++
		if calls == 2 {
			return da.SettledManifests{first, second, manifest(3)}, nil
		}
		return settled, nil
	}); err == nil {
		t.Fatal("archives that recovered different Batches were accepted")
	}
	// A manifest of the second Batch that the commitment does not cover.
	forged := second
	forged.AuthListCommitment = common.Hash{9}
	if err := n.InstallFinalizedRange(ctx, da.SettledManifests{first, forged}, nil, false); err == nil {
		t.Fatal("uncommitted manifest installed")
	}
	// The commitment covers this pair, but its second manifest is not the history.
	forgedID, err := da.SettledManifests{first, forged}.ID()
	if err != nil {
		t.Fatal(err)
	}
	wrong := f
	wrong.BatchCommitment = forgedID
	wrongView := view
	wrongView.FinalizedRecords = []protocol.FinalizedRange{wrong}
	if err := n.PublishSettlement(wrongView); err != nil {
		t.Fatal(err)
	}
	if _, err := n.PrepareFinalizedHistory(ctx, da.SettledManifests{first, forged}); err == nil || !strings.Contains(err.Error(), "manifest differs from recovered history") {
		t.Fatal("history that differs from the second manifest was prepared", err)
	}
	if err := n.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}

	coverage, err := da.VerifyRecoveryPair(pair, f, recovered(settled...))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.PruneSignatureBatch(ctx, coverage, 1); err == nil {
		t.Fatal("pruned without the finalized certificate")
	}
	attach, err := n.PrepareFinalizedHistory(ctx, settled)
	if err != nil {
		t.Fatal(err)
	}
	if err := attach(); err == nil || n.Halted() {
		t.Fatal("a settlement summary authorized replay without authenticated openings", err)
	}
	n.coordinator.VerifyFinality = fixtureFinality
	if err := attach(); err != nil {
		t.Fatal(err)
	}
	if err := n.InstallFinalizedRange(ctx, settled, nil, false); err != nil {
		t.Fatal("repeated installation", err)
	}
	for h := uint64(1); h <= 2; h++ {
		ref, err := n.evidenceRange(finalizedCoverageKey(h))
		if err != nil || ref != (protocol.HistoryEvidenceRange{Start: 1, End: 2, ID: id}) {
			t.Fatal("finalized coverage of height", h, ref, err)
		}
	}
	raw, err := n.History().FinalizedManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	if served, err := da.DecodeSettledManifests(raw); err != nil || !served.Equal(settled) {
		t.Fatal("stored manifests differ", err)
	}
	for _, single := range []common.Hash{firstID, secondID} {
		if _, err := n.History().FinalizedManifest(single); err == nil {
			t.Fatal("a Batch of the settlement is served alone")
		}
	}

	// A node without the heights installs both Batches from the same manifests.
	dst := installed(t, t.TempDir(), img)
	defer func() { _ = dst.Close() }()
	load := func(h uint64) (EvidenceHeight, error) {
		r, err := records.InstalledReplay(h)
		if err != nil {
			return EvidenceHeight{}, err
		}
		w, err := storage.ReadWitness(ctx, n.cl, h)
		if err != nil {
			return EvidenceHeight{}, err
		}
		source, err := storage.ReadArchiveSource(n.cl, h)
		if err != nil {
			return EvidenceHeight{}, err
		}
		input := EvidenceHeight{Record: r, Witness: w, Source: source, Keys: map[protocol.Hash]protocol.SigningKey{}}
		if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
			reveals, err := r.KeyRevealAuthStatements()
			if err != nil {
				return EvidenceHeight{}, err
			}
			for _, o := range reveals {
				pub, err := n.PublicKey(protocol.KeyRecord{Algorithm: o.Algorithm, KeyID: o.Context.KeyID})
				if err != nil {
					return EvidenceHeight{}, err
				}
				input.Keys[o.Context.KeyID] = protocol.SigningKey{Algorithm: o.Algorithm, PublicKey: pub}
			}
		}
		return input, nil
	}
	dst.coordinator.VerifyFinality = fixtureFinality
	if err := dst.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	if err := dst.InstallFinalizedRange(ctx, da.SettledManifests{first}, load, false); err == nil || dst.Head().H != 0 {
		t.Fatal("first Batch installed alone", err)
	}
	if err := dst.InstallFinalizedRange(ctx, da.SettledManifests{first, forged}, load, false); err == nil || dst.Head().H != 0 {
		t.Fatal("uncommitted manifest installed from loaded heights", err)
	}
	dst.coordinator.VerifyFinality = fixtureFinality
	if err := dst.PublishSettlement(wrongView); err != nil {
		t.Fatal(err)
	}
	if err := dst.InstallFinalizedRange(ctx, da.SettledManifests{first, forged}, load, false); err == nil || dst.Head().H != 0 || dst.Halted() {
		t.Fatal("a failed second Batch published or halted the staged prefix", err)
	}
	dst.coordinator.VerifyFinality = fixtureFinality
	if err := dst.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	dst.coordinator.VerifyFinality = fixtureObserver
	if err := dst.InstallFinalizedRange(ctx, settled, load, true); err == nil || !strings.Contains(err.Error(), "signer approval") || dst.Head().H != 0 || dst.Halted() {
		t.Fatal("observer approval advanced signer", err)
	}
	if err := dst.InstallFinalizedRange(ctx, settled, load, false); err != nil {
		t.Fatal(err)
	}
	if got := dst.Head(); got.H != 2 || got.BlockID != second.LastBlockID {
		t.Fatal("installed head", got)
	}
	if ref, err := dst.evidenceRange(finalizedCoverageKey(1)); err != nil || ref != (protocol.HistoryEvidenceRange{Start: 1, End: 2, ID: id}) {
		t.Fatal("finalized coverage after loading", ref, err)
	}
	t.Run("observer certificate retains independent signer evidence", func(t *testing.T) {
		ctx := t.Context()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		path := t.TempDir()
		receiver := installed(t, path, img)
		defer func() {
			if receiver != nil {
				_ = receiver.Close()
			}
		}()
		v, proof, load := installedTestRange(t, n, 1, 2)
		check(receiver.InstallSignatureRange(ctx, v, &proof, load))
		key, err := crypto.GenerateKey()
		check(err)
		journal := t.TempDir()
		reconcile := func() {
			t.Helper()
			signer, err := testkeys.Open(journal, key, l1source.ArchivedFacts{})
			check(err)
			defer func() { _ = signer.Close() }()
			check(receiver.CheckSigningHistory(signer))
			if signer.RetiredThrough() != 0 {
				t.Fatal("observer certificate retired signer duties")
			}
		}
		reconcile()
		receiver.coordinator.VerifyFinality = fixtureObserver
		check(receiver.PublishSettlement(view))
		attach, err := receiver.PrepareFinalizedHistory(ctx, settled)
		check(err)
		check(attach())
		check(receiver.Close())
		receiver, err = (&Coordinator{VerifyFinality: fixtureObserver}).Open(ctx, path, img)
		check(err)
		sig, final, err := receiver.History().EvidenceCoverage(1)
		check(err)
		if sig.End != 2 || final.ID != id {
			t.Fatal("lost independent coverage")
		}
		reconcile()
		check(receiver.InstallSignatureRange(ctx, v, &proof, nil))
		reconcile()
	})
	t.Run("restart at interior Batch boundary", func(t *testing.T) {
		dir := t.TempDir()
		receiver := installed(t, dir, img)
		defer func() {
			if receiver != nil {
				_ = receiver.Close()
			}
		}()
		receiver.coordinator.VerifyFinality = fixtureFinality
		if err := receiver.PublishSettlement(view); err != nil {
			t.Fatal(err)
		}
		receiver.afterSync = func(stage string) {
			if stage == "signature-height" {
				panic(stage)
			}
		}
		func() {
			defer func() {
				if r := recover(); r != "signature-height" {
					t.Fatalf("expected an interruption after the first Batch, got %v", r)
				}
			}()
			if err := receiver.InstallFinalizedRange(ctx, settled, load, false); err != nil {
				t.Fatal(err)
			}
		}()
		if receiver.Head().H != 0 || receiver.History().Head().H != 0 {
			t.Fatal("published an interior Batch endpoint")
		}
		if err := receiver.Close(); err != nil {
			t.Fatal(err)
		}
		receiver, err = (&Coordinator{VerifyFinality: fixtureFinality}).Open(t.Context(), dir, img)
		if err != nil || receiver.Head() != head {
			t.Fatal("restart failed to finish the entire settlement", err)
		}
		for h := uint64(1); h <= head.H; h++ {
			_, ref, err := receiver.History().EvidenceCoverage(h)
			if err != nil || ref != (protocol.HistoryEvidenceRange{Start: 1, End: head.H, ID: id}) {
				t.Fatal("missing complete coverage after recovery", h, ref, err)
			}
		}
	})
	t.Run("conflicting finalized Outbox", func(t *testing.T) {
		path := t.TempDir()
		conflict := installed(t, path, img)
		defer func() {
			if conflict != nil {
				_ = conflict.Close()
			}
		}()
		other, disputed, evidence := box, f, view
		other.Count++
		disputed.Outbox = &other
		evidence.FinalizedRecords = []protocol.FinalizedRange{disputed}
		conflict.coordinator.VerifyFinality = fixtureFinality
		if err := conflict.PublishSettlement(evidence); err != nil {
			t.Fatal(err)
		}
		if err := conflict.InstallFinalizedRange(ctx, settled, load, false); !errors.Is(err, consensus.ErrSafetyHalt) || conflict.Head().H != 0 {
			t.Fatal("staged endpoint conflicts with authenticated Outbox", err)
		}
		if err := conflict.Close(); err != nil {
			t.Fatal(err)
		}
		conflict, err = (&Coordinator{VerifyFinality: fixtureFinality}).Open(t.Context(), path, img)
		if err != nil || !conflict.Halted() || conflict.Head().H != 0 {
			t.Fatal("lost halt or advanced before conflict resolution", err)
		}
		for h := uint64(1); h <= head.H; h++ {
			step, err := conflict.evidenceStep(h)
			if err != nil || len(step.Record) == 0 || h == head.H && step.Outbox != box {
				t.Fatal("lost replay evidence for disputed range", h, err)
			}
		}
	})

	// Both Batches are released in one step, and the signer retires through the second.
	if err := n.PruneSignatureBatch(ctx, coverage, 2); err == nil {
		t.Fatal("pruned inside local window")
	}
	if err := n.PruneSignatureBatch(ctx, coverage, 1); err != nil {
		t.Fatal(err)
	}
	// Reopen without the retired signatures. Both heights must resolve the
	// same certificate and the full Manifest list must remain available.
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = (&Coordinator{VerifyFinality: fixtureFinality}).Open(t.Context(), path, img)
	if err != nil {
		t.Fatal("restart after signature retirement", err)
	}
	records = n.Records()
	raw, err = n.History().FinalizedManifest(id)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := da.DecodeSettledManifests(raw); err != nil || !got.Equal(settled) {
		t.Fatal("lost the settled Manifest list at restart", err)
	}
	for h := uint64(1); h <= 2; h++ {
		if _, err := records.InstalledRecord(h); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			t.Fatal("native signatures retained at height", h, err)
		}
	}
	if _, err := records.InstalledRecord(3); err != nil {
		t.Fatal("window lost", err)
	}
	p, err := n.SignatureProgress()
	if err != nil || p.Through != 2 || p.AcceptedID != f.ID {
		t.Fatal(p, err)
	}
	receipt, err := n.History().SignatureArchiveReceipt(id)
	if err != nil || receipt == nil || receipt.BatchCommitment != id || receipt.AcceptedID != f.ID || receipt.StartHeight != 1 || receipt.EndHeight != 2 || receipt.FailureDomains != [2]string{"east", "west"} {
		t.Fatal("receipt", receipt, err)
	}
	checkpoint, route, err := n.SignatureReleaseCheckpoint()
	if err != nil || checkpoint.ID != f.ID || checkpoint.BatchCommitment != id || checkpoint.Head != head.BlockAnchor() || route != view.Instance {
		t.Fatal("release checkpoint", checkpoint, err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signer.Close() }()
	// A persisted archive receipt cannot replace the authenticated L1 view
	// when an offline signer first retires at this endpoint after restart.
	if err := n.ReconcileSigningBatch(signer, coverage, 1, true); err == nil || signer.RetiredThrough() != 0 {
		t.Fatal("retired before refreshing finalized history", err)
	}
	if err := n.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	if err := n.ReconcileSigningBatch(signer, coverage, 1, true); err != nil {
		t.Fatal(err)
	}
	if signer.RetiredThrough() != 2 {
		t.Fatal("signer fence", signer.RetiredThrough())
	}
}

// Synthetic L1 facts isolate the installation and transport tests.
// Live archive tests use the native verifier and actual registered proofs.
func fixtureFinality(o *publication.NativeOpening, img *genesis.Image, instance common.Hash, f protocol.FinalizedRange, first da.BatchManifest) (bool, error) {
	if o != nil || f.ProofConfigHash != (common.Hash{}) || instance == (common.Hash{}) || first.NetworkInstanceID != img.NetworkInstanceID() {
		return false, errors.New("unexpected synthetic settlement")
	}
	return true, nil
}

func fixtureObserver(o *publication.NativeOpening, img *genesis.Image, instance common.Hash, f protocol.FinalizedRange, m da.BatchManifest) (bool, error) {
	_, err := fixtureFinality(o, img, instance, f, m)
	return false, err
}
