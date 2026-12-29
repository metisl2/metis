package node

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/internal/testsettlement"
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
	m, _, err := da.BuildBatch([][]byte{raw}, n.image.Schedule, n.image.GenesisAnchorRoot(), n.SourceInput)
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
	withdrawn := errors.New("west withdrew historical approval")
	var revoke bool
	restore := func(archive da.RecoveryArchive) (da.ArchiveRecovery, error) {
		return da.ArchiveRecovery{Manifests: da.SettledManifests{m}, CheckPolicy: func(accepted common.Hash) error {
			if accepted != f.ID {
				t.Fatal("wrong approval endpoint", accepted)
			}
			if revoke && archive.FailureDomain == "west" {
				return withdrawn
			}
			return nil
		}}, nil
	}
	coverage, err := da.VerifyRecoveryPair([]da.RecoveryArchive{{FailureDomain: "east", Root: t.TempDir()}, {FailureDomain: "west", Root: t.TempDir()}}, f, restore)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.PruneSignatureBatch(t.Context(), da.RecoveryCoverage{}, 2); err == nil {
		t.Fatal("missing archive coverage authorized deletion")
	}
	if err := n.PruneSignatureBatch(t.Context(), coverage, 2); err == nil {
		t.Fatal("unfinalized prune succeeded")
	}
	if err := n.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
		t.Fatal(err)
	}
	if err := n.InstallFinalizedRange(t.Context(), da.SettledManifests{m}, nil); err != nil {
		t.Fatal(err)
	}
	wantReplay, err := n.cl.Get(storage.ReplayKey(head.H))
	if err != nil {
		t.Fatal(err)
	}
	export := func() []byte {
		t.Helper()
		view := n.History()
		input, err := view.Records().InstalledNativeReplay(head.H)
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
	revoke = true
	if err := n.ReconcileSigningBatch(signer, coverage, 2, true); !errors.Is(err, withdrawn) || signer.RetiredThrough() != 0 {
		t.Fatal("withdrawn approval allowed signer retirement", err)
	}
	revoke = false
	if err := n.ReconcileSigningBatch(signer, coverage, 2, true); err != nil {
		t.Fatal(err)
	}
	if signer.RetiredThrough() != 1 {
		t.Fatal("signer fence missing")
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
	n.afterSync = func(stage string) {
		if stage == "signature-prune-staged" {
			revoke = true
		}
	}
	if err := n.PruneSignatureBatch(t.Context(), coverage, 2); !errors.Is(err, withdrawn) {
		t.Fatal("approval changed after staging", err)
	}
	if p, err := n.SignatureProgress(); err != nil || p != (SignatureProgress{}) {
		t.Fatal("rejected prune advanced", p, err)
	}
	if signed, err := records.InstalledRecord(1); err != nil || !bytes.Equal(raw, signed) {
		t.Fatal("rejected prune lost signature", err)
	}
	n.afterSync = nil
	revoke = false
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
		if got, err := replay.MarshalSSZ(); err != nil || !bytes.Equal(got, wantReplay) {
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
	n, err = OpenNodeContext(t.Context(), dir, img)
	if err != nil {
		t.Fatal(err)
	}
	checkPruned()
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
	setup := func(n *Node) (da.RecoveryCoverage, error) {
		var raws [][]byte
		for h := uint64(1); h <= 2; h++ {
			raw, err := os.ReadFile(filepath.Join(src, fmt.Sprintf("%d.ssz", h)))
			if err != nil {
				return da.RecoveryCoverage{}, err
			}
			raws = append(raws, raw)
		}
		m, _, err := da.BuildBatch(raws, n.image.Schedule, n.image.GenesisAnchorRoot(), n.SourceInput)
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
		if err := n.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
			return da.RecoveryCoverage{}, err
		}
		if err := n.InstallFinalizedRange(t.Context(), da.SettledManifests{m}, nil); err != nil {
			return da.RecoveryCoverage{}, err
		}
		return da.VerifyRecoveryPair([]da.RecoveryArchive{{FailureDomain: "a", Root: src}, {FailureDomain: "b", Root: n.cl.Path()}}, f, testsettlement.FixedRecovery(m))
	}
	if dir != "" {
		n, err := OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		coverage, err := setup(n)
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
			n, err = OpenNode(dir, img)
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
				if history, err := storage.ReadArchiveSource(n.cl, h); err != nil || len(history) == 0 {
					t.Fatalf("lost native UPDATE proof at H%d: %v", h, err)
				}
			}
			if p.Through == 0 {
				coverage, err := setup(n)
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
	m, _, err := da.BuildBatch(records, n.image.Schedule, n.image.GenesisAnchorRoot(), n.SourceInput)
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
	if err := n.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
		t.Fatal(err)
	}
	if err := n.InstallFinalizedRange(t.Context(), da.SettledManifests{m}, nil); err != nil {
		t.Fatal(err)
	}
	c, err := da.VerifyRecoveryPair([]da.RecoveryArchive{{FailureDomain: "a", Root: t.TempDir()}, {FailureDomain: "b", Root: t.TempDir()}}, f, testsettlement.FixedRecovery(m))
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
				r, err := n.Records().InstalledNativeReplay(h)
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
				if err := dst.PublishSettlement(protocol.SettlementFacts{Network: n.image.NetworkInstanceID(), Genesis: n.image.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
					t.Fatal(err)
				}
			}
			install := func() error {
				if method == "finalized" {
					return dst.InstallFinalizedRange(ctx, da.SettledManifests{m}, load)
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

// Covering already installed records does not authenticate the earlier
// offline installation for a signer's independent journal.
func TestOfflineSignaturePrune(t *testing.T) {
	t.Parallel()
	src := archivedSourceDirectory(t)
	checkOfflineSignaturePrune(t, src, src, "")
}

func TestBoundOfflineSignaturePrune(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the archived two-range settlement fixture")
	}
	checkOfflineSignaturePrune(t, filepath.Join(fixture, "source"), filepath.Join(fixture, "history"), fixture)
}

func checkOfflineSignaturePrune(t *testing.T, network, src, fixture string) {
	t.Helper()
	img := testgenesis.ApprovedFrom(t, network)
	path := t.TempDir()
	n := installed(t, path, img)
	defer func() {
		if n != nil {
			_ = n.Close()
		}
	}()
	var records [][]byte
	for h := 1; h <= 2; h++ {
		raw, err := os.ReadFile(filepath.Join(src, fmt.Sprintf("%d.ssz", h)))
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, raw)
	}
	signed, err := protocol.DecodeRecord(records[0])
	if err != nil {
		t.Fatal(err)
	}
	replay, err := signed.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	history, err := jsonfile.Read[l1source.History](filepath.Join(src, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.StageReplayHistory(&history, new(replay.Public())); err != nil {
		t.Fatal(err)
	}
	if err := n.ApplyAcceptedReplay(t.Context(), &replay); err != nil {
		t.Fatal(err)
	}
	if err := n.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
		t.Fatal(err)
	}
	var settled da.SettledManifests
	var first publication.Settlement
	if fixture == "" {
		m, _, err := da.BuildBatch(records, img.Schedule, n.image.GenesisAnchorRoot(), n.SourceInput)
		if err != nil {
			t.Fatal(err)
		}
		settled = da.SettledManifests{m}
	} else {
		tail, err := jsonfile.Read[publication.Settlement](filepath.Join(fixture, "next.verified-publication.json"))
		if err != nil {
			t.Fatal(err)
		}
		pubs, err := publication.VerifyFinalized(t.Context(), img, filepath.Join(fixture, "route.json"), filepath.Join(fixture, "publication-evidence-next"), 5, tail.AcceptedID, publication.ExactEndpoint)
		if err != nil || len(pubs) != 2 || pubs[0].Accepted.H != 2 {
			t.Fatal("expected a finalized H2 prefix", err)
		}
		first = pubs[0]
		for _, batch := range first.Batches {
			settled = append(settled, batch.Manifest)
		}
	}
	id, err := settled.ID()
	if err != nil {
		t.Fatal(err)
	}
	head, err := n.Records().InstalledHeadAt(2)
	if err != nil {
		t.Fatal(err)
	}
	box, err := n.InstalledOutbox(head)
	if err != nil {
		t.Fatal(err)
	}
	final := protocol.FinalizedRange{Head: head.BlockAnchor(), ID: common.Hash{1}, BatchCommitment: id, RegisteredID: common.Hash{2}, Outbox: &box}
	instance := common.Hash{3}
	if fixture != "" {
		deployment, facts := testsettlement.ArchiveFacts(t, fixture, []publication.Settlement{first})
		instance, final = deployment, facts[0]
		evidence, err := first.FinalizedEvidence()
		if err != nil {
			t.Fatal(err)
		}
		if err := n.BindRecoveredRange(t.Context(), evidence, final.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.PublishSettlement(protocol.SettlementFacts{Network: img.NetworkInstanceID(), Genesis: img.Commitments.GenesisBlockID, Instance: instance, Finalized: new(head.BlockAnchor()), FinalizedID: final.ID, FinalizedRecords: []protocol.FinalizedRange{final}}); err != nil {
		t.Fatal(err)
	}
	attach, err := n.PrepareFinalizedHistory(t.Context(), settled)
	if err != nil {
		t.Fatal(err)
	}
	if err := attach(); err != nil {
		t.Fatal(err)
	}
	coverage, err := da.VerifyRecoveryPair([]da.RecoveryArchive{{FailureDomain: "east", Root: t.TempDir()}, {FailureDomain: "west", Root: t.TempDir()}}, final, testsettlement.FixedRecovery(settled...))
	if err != nil {
		t.Fatal(err)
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
	rejectPrune := func() {
		t.Helper()
		if err := n.PruneSignatureBatch(t.Context(), coverage, 1); err == nil || n.Halted() {
			t.Fatal("missing or damaged recovery reference allowed pruning or caused a halt", err)
		}
		if p, err := n.SignatureProgress(); err != nil || p.Through != 0 {
			t.Fatal("rejected replacement advanced signature progress", p, err)
		}
		if _, err := n.Records().InstalledRecord(2); err != nil {
			t.Fatal("rejected replacement released the online suffix", err)
		}
	}
	if fixture == "" {
		if _, err := n.authenticatedReplay(1); err == nil || !strings.Contains(err.Error(), "unsigned replay missing finalized publication") {
			t.Fatal("bare replay marker passed offline authentication", err)
		}
		rejectPrune()
		return
	}
	check := func() {
		t.Helper()
		if got, err := n.authenticatedReplay(1); err != nil || !got.Equal(replay.Public()) {
			t.Fatal("lost offline replay", err)
		}
		if _, err := n.signingReplay(2); err != nil {
			t.Fatal("lost online authentication of native suffix", err)
		}
		if err := n.CheckSigningHistory(signer); err == nil || n.Halted() {
			t.Fatal("offline prefix authorized signing or caused a conflict", err)
		}
		if has, err := n.cl.Has(storage.FinalizedReplayKey(1)); err != nil || has {
			t.Fatal("wrote online authority for offline prefix", err)
		}
		for h := uint64(1); h <= 2; h++ {
			if raw, err := storage.ReadArchiveSource(n.cl, h); err != nil || len(raw) == 0 {
				t.Fatalf("lost History at H%d: %v", h, err)
			}
		}
	}
	check()
	// An offline height without a signature Sidecar is still part of the
	// atomic replacement. The native History cannot mask a damaged active
	// recovery reference, even when the installed record itself is intact.
	link, err := n.cl.Get(recoveredHeightKey(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.cl.Put(recoveredHeightKey(1), id[:]); err != nil {
		t.Fatal(err)
	}
	rejectPrune()
	if err := n.cl.Put(recoveredHeightKey(1), link); err != nil {
		t.Fatal(err)
	}
	if err := n.PruneSignatureBatch(t.Context(), coverage, 1); err != nil {
		t.Fatal(err)
	}
	if p, err := n.SignatureProgress(); err != nil || p.Through != 2 || p.RemovedSidecars != 1 {
		t.Fatal("incorrect mixed pruning", p, err)
	}
	check()
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(path, img)
	if err != nil {
		t.Fatal(err)
	}
	check()
	t.Run("late notice after Accepted recovery", func(t *testing.T) {
		checkRecoveredAuctionNotice(t, n, signed)
	})
}
