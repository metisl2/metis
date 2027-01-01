package node

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

func TestFinalizedSignaturePrune(t *testing.T) {
	t.Parallel()
	src := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, src)
	dir := t.TempDir()
	n := installed(t, dir, img)
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
		t.Fatal(err)
	}
	records := n.Records()
	raw, err := records.InstalledRecord(1)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := da.BuildBatch([][]byte{raw}, n.image.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	// The Accepted record carries the commitment to the settled Batches, not a Batch's ID.
	id, err := da.SettledManifests{m}.ID()
	if err != nil {
		t.Fatal(err)
	}
	head, err := records.InstalledHeadAt(1)
	if err != nil {
		t.Fatal(err)
	}
	fees := captureFeeHistory(t, n, n.GetHeader(head.ExecutionHash, head.E))
	fees.assertTxLookup(t, n, true)
	box, err := n.InstalledOutbox(head)
	if err != nil {
		t.Fatal(err)
	}
	f := protocol.FinalizedRange{Head: head.BlockAnchor(), ID: common.Hash{1}, BatchCommitment: id, RegisteredID: common.Hash{2}, Outbox: &box}
	coverage, err := da.VerifyRecoveryPair([]da.RecoveryArchive{{FailureDomain: "east", Root: t.TempDir()}, {FailureDomain: "west", Root: t.TempDir()}}, f, func(da.RecoveryArchive) (da.SettledManifests, error) { return da.SettledManifests{m}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := n.PruneSignatureBatch(t.Context(), da.RecoveryCoverage{}, 2); err == nil {
		t.Fatal("missing archive coverage authorized deletion")
	}
	if err := n.PruneSignatureBatch(t.Context(), coverage, 2); err == nil {
		t.Fatal("unfinalized prune succeeded")
	}
	n.coordinator.VerifyFinality = fixtureFinality
	if err := n.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
		t.Fatal(err)
	}
	if err := n.InstallFinalizedRange(t.Context(), da.SettledManifests{m}, nil, false); err != nil {
		t.Fatal(err)
	}
	wantReplay, err := n.cl.Get(storage.ReplayKey(head.H))
	if err != nil {
		t.Fatal(err)
	}
	export := func() []byte {
		t.Helper()
		view := n.History()
		input, err := view.Records().InstalledReplay(head.H)
		if err != nil {
			t.Fatal(err)
		}
		var row bytes.Buffer
		if err := view.WriteTransition(t.Context(), &row, &input); err != nil {
			t.Fatal(err)
		}
		return row.Bytes()
	}
	wantRow := export()
	pin := common.Hash{7}
	if err := n.PinSignatureRange(pin, 1, 1); err != nil {
		t.Fatal(err)
	}
	if err := n.PruneSignatureBatch(t.Context(), coverage, 2); err == nil {
		t.Fatal("pinned height lost")
	}
	if err := n.ReleaseSignaturePin(pin); err != nil {
		t.Fatal(err)
	}
	if err := n.PruneSignatureBatch(t.Context(), coverage, 3); err == nil {
		t.Fatal("pruned inside local window")
	}
	// A restart between the independent commits may leave the signer ahead of CL GC.
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signer.Close() }()
	if err := n.ReconcileSigningBatch(signer, coverage, 3, true); err == nil {
		t.Fatal("retired within local window")
	}
	if err := n.ReconcileSigningBatch(signer, coverage, 2, true); err != nil {
		t.Fatal(err)
	}
	if signer.RetiredThrough() != 1 {
		t.Fatal("signer fence missing")
	}
	// The successful fence check cannot retain authorization across a policy change.
	n.coordinator.VerifyFinality = fixtureObserver
	if err := n.CheckSigningHistory(signer); !errors.Is(err, errObserverOnly) || n.Halted() {
		t.Fatal("cached signing approval survived withdrawal", err)
	}
	n.coordinator.VerifyFinality = fixtureFinality
	if err := n.CheckSigningHistory(signer); err != nil {
		t.Fatal(err)
	}
	if _, err := records.InstalledRecord(1); err != nil {
		t.Fatal("signer commit changed CL history", err)
	}
	if _, err := n.CompactSignatureHistory(1, 1); err != nil {
		t.Fatal(err)
	}
	before, err := storage.DatabaseFileBytes(n.cl.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := n.PruneSignatureBatch(t.Context(), coverage, 2); err != nil {
		t.Fatal(err)
	}
	p, err := n.SignatureProgress()
	if err != nil || p.Through != 1 || p.RemovedSidecars != 1 || p.ReleasedBytes == 0 || p.AcceptedID != f.ID {
		t.Fatal(p, err)
	}
	checkPruned := func() {
		t.Helper()
		if present, err := n.cl.Has(storage.SignatureSidecarKey(head.H)); err != nil || present {
			t.Fatalf("H%d signature sidecar still present: %v, %v", head.H, present, err)
		}
		records := n.Records()
		if _, err := records.InstalledRecord(head.H); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			t.Fatal("native signatures still available", err)
		}
		if _, err := records.InstalledRecord(head.H + 1); err != nil {
			t.Fatal("window lost", err)
		}
		if got, err := n.SignatureProgress(); err != nil || got != p {
			t.Fatal("changed pruning progress", got, err)
		}
		if got, err := records.InstalledHeadAt(head.H); err != nil || got != head {
			t.Fatal("changed installed head at pruned height", got, err)
		}
		replay, err := n.signingReplay(head.H)
		if err != nil {
			t.Fatal("signer lost authenticated inputs", err)
		}
		if got, err := protocol.MarshalSSZ(&replay); err != nil || !bytes.Equal(got, wantReplay) {
			t.Fatal("changed authenticated replay at pruned height", err)
		}
		if !bytes.Equal(export(), wantRow) {
			t.Fatal("signature pruning changed conditional transition bytes")
		}
		fees.assertBlock(t, n)
		fees.assertTxLookup(t, n, true)
	}
	checkPruned()
	if _, err := n.CompactSignatureHistory(1, 1); err != nil {
		t.Fatal(err)
	}
	checkPruned()
	after, err := storage.DatabaseFileBytes(n.cl.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("H1 CL database files before=%d B after=%d B sidecar release=%d B", before, after, p.ReleasedBytes)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = (&Coordinator{VerifyFinality: fixtureFinality}).Open(t.Context(), dir, img)
	if err != nil {
		t.Fatal(err)
	}
	checkPruned()
}

func pruneFixture(t *testing.T, src string, n *Node) (da.RecoveryCoverage, error) {
	var raws [][]byte
	for h := uint64(1); h <= 2; h++ {
		raw, err := os.ReadFile(filepath.Join(src, fmt.Sprintf("%d.ssz", h)))
		if err != nil {
			return da.RecoveryCoverage{}, err
		}
		raws = append(raws, raw)
	}
	m, _, err := da.BuildBatch(raws, n.image.Schedule)
	if err != nil {
		return da.RecoveryCoverage{}, err
	}
	// The Accepted record carries the commitment to the settled Batches, not a Batch's ID.
	id, err := da.SettledManifests{m}.ID()
	if err != nil {
		return da.RecoveryCoverage{}, err
	}
	head, err := n.Records().InstalledHeadAt(2)
	if err != nil {
		return da.RecoveryCoverage{}, err
	}
	box, err := n.InstalledOutbox(head)
	if err != nil {
		return da.RecoveryCoverage{}, err
	}
	f := protocol.FinalizedRange{Head: head.BlockAnchor(), ID: common.Hash{1}, BatchCommitment: id, RegisteredID: common.Hash{2}, Outbox: &box}
	n.coordinator.VerifyFinality = fixtureFinality
	if err := n.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
		return da.RecoveryCoverage{}, err
	}
	if err := n.InstallFinalizedRange(t.Context(), da.SettledManifests{m}, nil, false); err != nil {
		return da.RecoveryCoverage{}, err
	}
	return da.VerifyRecoveryPair([]da.RecoveryArchive{{FailureDomain: "a", Root: src}, {FailureDomain: "b", Root: n.cl.Path()}}, f, func(da.RecoveryArchive) (da.SettledManifests, error) { return da.SettledManifests{m}, nil })
}

func TestSignaturePrunePreparation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	src := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, src))
	defer func() { _ = n.Close() }()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(n.ReplayDirectory(ctx, src, 3, nil))
	coverage, err := pruneFixture(t, src, n)
	check(err)
	head := n.Head()
	prepare := func() func() error {
		t.Helper()
		commit, err := n.PrepareSignaturePrune(ctx, coverage)
		check(err)
		return func() error {
			n.coordinator.Lock()
			defer n.coordinator.Unlock()
			return commit(1)
		}
	}
	unchanged := func() {
		t.Helper()
		p, err := n.SignatureProgress()
		check(err)
		if p != (SignatureProgress{}) || n.Head() != head || n.Halted() {
			t.Fatal("failed preparation changed the durable cursor or head")
		}
		for h := uint64(1); h <= 2; h++ {
			_, err := n.Records().InstalledRecord(h)
			check(err)
		}
	}
	// A pin arriving even briefly invalidates the prepared generation.
	commit := prepare()
	owner := common.Hash{7}
	check(n.PinSignatureRange(owner, 1, 2))
	check(n.ReleaseSignaturePin(owner))
	if err := commit(); !errors.Is(err, errHistoryChanged) {
		t.Fatal("committed across an intervening custody change", err)
	}
	unchanged()

	// A live observation can change without any local history write.
	commit = prepare()
	facts := *n.settlement.facts()
	check(n.PublishSettlement(protocol.SettlementFacts{Network: facts.Network, Instance: facts.Instance, Genesis: facts.Genesis}))
	if err := commit(); err == nil {
		t.Fatal("committed without current finalized endpoints")
	}
	unchanged()
	check(n.PublishSettlement(facts))

	// Cache pressure must not cause a new full-range read under the writer.
	// The approval callback sees a warm entry on a normal verifiedRange hit.
	commit = prepare()
	n.authentication.ready.Purge()
	checked := false
	n.coordinator.VerifyFinality = func(o *publication.NativeOpening, img *genesis.Image, instance common.Hash, f protocol.FinalizedRange, m da.BatchManifest) (bool, error) {
		if n.authentication.ready.Len() != 0 {
			t.Fatal("reopened the entire certificate during commit")
		}
		checked = true
		return fixtureFinality(o, img, instance, f, m)
	}
	check(commit())
	p, err := n.SignatureProgress()
	check(err)
	if !checked || p.Through != 2 || p.RemovedSidecars != 2 || n.Halted() || n.Head() != head {
		t.Fatal("release did not recheck approval and commit the exact interval")
	}
}

func TestRetirementRequiresBoundHistory(t *testing.T) {
	t.Parallel()
	src := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, src)
	for _, name := range []string{"corrupt replay", "wrong sidecar", "conflicting binding", "conflicting proof", "conflicting offline", "approval withdrawn", "prepared partial overlap"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			n := installed(t, t.TempDir(), img)
			defer func() { _ = n.Close() }()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(n.ReplayDirectory(ctx, src, 3, nil))
			coverage, err := pruneFixture(t, src, n)
			check(err)
			head := n.Head()
			manifests, _, _ := coverage.Settlement()
			commitment, err := manifests.ID()
			check(err)
			prune := func() error { return n.PruneSignatureBatch(ctx, coverage, 1) }
			bad := append(common.Hash{1}.Bytes(), common.Hash{2}.Bytes()...)
			switch name {
			case "corrupt replay":
				// A local digest adjusted along with the wrong row does not
				// substitute for reconstructing the full ordered commitments.
				wrong, err := n.cl.Get(storage.ReplayKey(2))
				check(err)
				hash, err := protocol.ReplayRecordHash(1, wrong)
				check(err)
				check(n.cl.Put(storage.ReplayKey(1), wrong))
				check(n.cl.Delete(storage.SignatureSidecarKey(1)))
				check(n.cl.Put(storage.FinalizedReplayKey(1), append(common.Hash{1}.Bytes(), hash[:]...)))
			case "wrong sidecar":
				wrong, err := n.cl.Get(storage.SignatureSidecarKey(2))
				check(err)
				check(n.cl.Put(storage.SignatureSidecarKey(1), wrong))
			case "conflicting binding":
				check(n.cl.Put(storage.FinalizedReplayKey(1), bad))
			case "conflicting proof":
				check(n.cl.Put(storage.SignatureReplayKey(1), bad))
			case "conflicting offline":
				check(n.cl.Put(storage.AuthenticatedReplayKey(1), bad[common.HashLength:]))
			case "approval withdrawn":
				n.afterSync = func(stage string) {
					if stage == "signature-prune-staged" {
						n.coordinator.VerifyFinality = fixtureObserver
					}
				}
			case "prepared partial overlap":
				check(prune())
				// H2 is a partial overlap with the same settled interval as H1.
				release := func() error { return n.CheckSignatureRelease(ctx, 2, 2, common.Hash{3}) }
				check(release())
				key := storage.FinalizedReplayKey(1)
				ref, err := n.cl.Get(key)
				check(err)
				ref[len(ref)-1] ^= 1
				check(n.cl.Put(key, ref))
				if err := release(); err == nil || n.Head() != head || n.Halted() {
					t.Fatal("released Prepared with a damaged interval binding", err)
				}
				ref[len(ref)-1] ^= 1
				check(n.cl.Put(key, ref))
				check(release())
				return
			}
			before, err := n.cl.Get(storage.SignatureSidecarKey(2))
			check(err)
			if err := prune(); err == nil || n.Halted() || n.Head() != head {
				t.Fatal("reclamation must reject the range without changing the installed head", err)
			}
			progress, err := n.SignatureProgress()
			check(err)
			receipt, err := n.SignatureArchiveReceipt(commitment)
			check(err)
			after, err := n.cl.Get(storage.SignatureSidecarKey(2))
			check(err)
			if progress != (SignatureProgress{}) || receipt != nil || !bytes.Equal(before, after) {
				t.Fatal("failed reclamation changed the watermark, coverage or signature")
			}
		})
	}
}

// Interrupt the actual Pebble process, including the interval after Write
// returns and before the explicit sync. Either durable outcome is valid there.
func TestSignaturePruneCrash(t *testing.T) {
	t.Parallel()
	const childDir = "METIS_TEST_PRUNE_CRASH_DIR"
	const exitAtBoundary = 84
	dir := os.Getenv(childDir)
	src := os.Getenv("METIS_TEST_PRUNE_SOURCE")
	if dir == "" {
		src = archivedSourceDirectory(t)
	}
	img := testgenesis.ApprovedFrom(t, src)
	if dir != "" {
		n, err := (&Coordinator{VerifyFinality: fixtureFinality}).Open(t.Context(), dir, img)
		if err != nil {
			t.Fatal(err)
		}
		coverage, err := pruneFixture(t, src, n)
		if err != nil {
			t.Fatal(err)
		}
		n.afterSync = func(s string) {
			if s == os.Getenv("METIS_TEST_PRUNE_STAGE") {
				os.Exit(exitAtBoundary)
			}
		}
		t.Fatal("missed crash boundary", n.PruneSignatureBatch(t.Context(), coverage, 1))
	}
	for _, stage := range []string{"signature-prune-staged", "signature-prune-written", "signature-prune-synced"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			n := installed(t, dir, img)
			if err := n.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
				t.Fatal(err)
			}
			want := n.Head()
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSignaturePruneCrash$")
			cmd.Env = append(os.Environ(), childDir+"="+dir, "METIS_TEST_PRUNE_SOURCE="+src, "METIS_TEST_PRUNE_STAGE="+stage)
			out, err := cmd.CombinedOutput()
			var crash *exec.ExitError
			if !errors.As(err, &crash) || crash.ExitCode() != exitAtBoundary {
				t.Fatalf("child failed: %v %s", err, out)
			}
			n, err = (&Coordinator{VerifyFinality: fixtureFinality}).Open(t.Context(), dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			p, err := n.SignatureProgress()
			if err != nil || n.Head() != want || p.Through != 0 && p.Through != 2 || p.Through != p.RemovedSidecars {
				t.Fatal("partial commit", p, err)
			}
			_, ref, err := n.History().EvidenceCoverage(2)
			if err != nil || ref.End != 2 {
				t.Fatal("lost installed finalized range", err)
			}
			receipt, err := n.History().SignatureArchiveReceipt(ref.ID)
			if err != nil || (receipt != nil) != (p.Through == 2) {
				t.Fatal("archive receipt differs from durable cursor", receipt, p, err)
			}
			if stage == "signature-prune-staged" && p.Through != 0 || stage == "signature-prune-synced" && p.Through != 2 {
				t.Fatal(stage, p)
			}
			for h := uint64(1); h <= 2; h++ {
				_, err := n.Records().InstalledRecord(h)
				if p.Through == 0 && err != nil || p.Through == 2 && !errors.Is(err, storage.ErrSignedRecordUnavailable) {
					t.Fatal("partial sidecar deletion", h, err)
				}
				if _, err := n.signingReplay(h); err != nil {
					t.Fatal("lost installed authentication", err)
				}
			}
			if p.Through == 0 {
				coverage, err := pruneFixture(t, src, n)
				if err != nil {
					t.Fatal(err)
				}
				if err := n.PruneSignatureBatch(t.Context(), coverage, 1); err != nil {
					t.Fatal("retry", err)
				}
			}
		})
	}
}

// Replay the original four-height ledger through the negative PoP penalty and
// its subsequent settlement after releasing both detached witness forms.
func checkPrunedKeyRevealPenalty(t *testing.T, n *Node, steps []requestStep, ref protocol.KeyRevealCommitment, wantCustody state.Custody) {
	t.Helper()
	records := make([][]byte, len(steps))
	for i := range steps {
		records[i] = steps[i].Record
	}
	m, _, err := da.BuildBatch(records, n.image.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	// The Accepted record carries the commitment to the settled Batches, not a Batch's ID.
	id, err := da.SettledManifests{m}.ID()
	if err != nil {
		t.Fatal(err)
	}
	head := n.Head()
	outbox, err := n.InstalledOutbox(head)
	if err != nil {
		t.Fatal(err)
	}
	f := protocol.FinalizedRange{ID: common.Hash{6}, BatchCommitment: id, RegisteredID: common.Hash{4}, Head: head.BlockAnchor(), Outbox: &outbox}
	n.coordinator.VerifyFinality = fixtureFinality
	if err := n.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
		t.Fatal(err)
	}
	if err := n.InstallFinalizedRange(t.Context(), da.SettledManifests{m}, nil, false); err != nil {
		t.Fatal(err)
	}
	c, err := da.VerifyRecoveryPair([]da.RecoveryArchive{{FailureDomain: "a", Root: t.TempDir()}, {FailureDomain: "b", Root: t.TempDir()}}, f, func(da.RecoveryArchive) (da.SettledManifests, error) { return da.SettledManifests{m}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := n.KeyRevealSidecar(ref); !ok {
		t.Fatal("missing pre-GC NORMAL PoP")
	}
	if err := n.PruneSignatureBatch(t.Context(), c, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.KeyRevealSidecar(ref); ok {
		t.Fatal("released PoP still available")
	}
	if _, err := n.PublicKey(protocol.KeyRecord{KeyID: ref.KeyID, Algorithm: ref.Algorithm}); err != nil {
		t.Fatal("revealed key lost", err)
	}
	if _, err := n.Records().InstalledRecord(3); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("negative PoP sidecar survived", err)
	}
	ctx := t.Context()
	routeID := common.Hash{5}
	j, err := da.InstalledSignatureJournal(ctx, 1, head.H, 1, n.image.Schedule, n.Records())
	if err != nil {
		t.Fatal(err)
	}
	proof := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: routeID, VerifyingKeyID: routeID, FormatID: routeID, PublicValues: j.Bytes(), Proof: []byte{1}}
	for _, method := range []string{"signature", "finalized"} {
		t.Run(method+" post-GC recovery", func(t *testing.T) {
			dst := installed(t, t.TempDir(), n.image)
			defer func() { _ = dst.Close() }()
			keyRef := protocol.KeyRecord{Algorithm: ref.Algorithm, KeyID: ref.KeyID}
			pub, err := n.PublicKey(keyRef)
			if err != nil {
				t.Fatal(err)
			}
			var opening []byte
			load := func(h uint64) (EvidenceHeight, error) {
				r, err := n.Records().InstalledReplay(h)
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
				input := EvidenceHeight{Record: r, Witness: w, Source: source}
				if h == head.H && opening != nil {
					input.Keys = map[protocol.Hash]protocol.SigningKey{ref.KeyID: {Algorithm: ref.Algorithm, PublicKey: opening}}
				}
				return input, nil
			}
			if method == "finalized" {
				dst.coordinator.VerifyFinality = fixtureFinality
				if err := dst.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
					t.Fatal(err)
				}
			}
			install := func() error {
				if method == "finalized" {
					return dst.InstallFinalizedRange(ctx, da.SettledManifests{m}, load, false)
				}
				return dst.InstallSignatureRange(ctx, testRangeVerifier{j}, &proof, load)
			}
			for _, bad := range [][]byte{nil, []byte("wrong public key")} {
				opening = bad
				if err := install(); err == nil || dst.Head().H != 0 {
					t.Fatal("unavailable NORMAL opening published a range", err)
				}
			}
			opening = pub
			if err := install(); err != nil {
				t.Fatal(err)
			}
			for h := uint64(1); h <= head.H; h++ {
				got, err := dst.Records().InstalledHeadAt(h)
				if err != nil {
					t.Fatal(err)
				}
				want, err := n.Records().InstalledHeadAt(h)
				if err != nil || got != want {
					t.Fatalf("post-GC H%d differs from native: %v", h, err)
				}
			}
			// A state checkpoint removes access to the historical parent state.
			// The installed canonical obligations still authenticate the full
			// negative-PoP representation from the original signing archive.
			view := *dst.History()
			backend := *view.installedBackend
			backend.base = &installedBase{Head: head}
			view.installedBackend = &backend
			if _, err := view.VerifyInstalledRecord(3, steps[2].Record); err != nil {
				t.Fatal("historical role verification after CL state reclamation", err)
			}
			got, err := dst.PublicKey(keyRef)
			if err != nil || !bytes.Equal(got, pub) || dst.native.Custody != wantCustody {
				t.Fatal("post-GC key or penalty differs", err)
			}
		})
	}
	replay, err := n.History().replayedNode(t.Context(), head.H)
	if err != nil || replay.Head() != head || replay.native.Custody != wantCustody {
		t.Fatal("pruned penalty replay differs", err)
	}
}
