package noderun

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/proofverify"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

type archiveIntervals struct {
	root, source, history, route, evidence string
	s                                      *service
	pubs                                   []publication.Settlement
	view                                   protocol.SettlementFacts
}

func checkArchiveError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (d archiveIntervals) signedNode(t *testing.T) *service {
	t.Helper()
	s := serviceAtGenesis(t, d.source, "")
	checkArchiveError(t, s.bootstrap(t.Context(), d.history, 5))
	connectFinalityFixture(t, s, d.root, d.route)
	return s
}

// Compare the entire authenticated mount even when maintenance selects only
// the first interval. The two local results model the verifier boundary.
func (d archiveIntervals) checkMounts(t *testing.T, pair []da.RecoveryArchive) {
	for i, name := range []string{"H2", "H5"} {
		t.Run(name, func(t *testing.T) {
			s := d.signedNode(t)
			before := s.node.Head()
			view := d.view
			view.FinalizedRecords = slices.Clone(view.FinalizedRecords)
			a := d.pubs[i].Accepted
			a.ProofConfigHash[0] ^= 1
			route, err := publication.ReadRoute(d.route, s.image)
			checkArchiveError(t, err)
			f := &view.FinalizedRecords[i]
			f.ProofConfigHash = a.ProofConfigHash
			f.ID = crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), route.Network[:], route.Instance[:], a.RecordABI())
			checkArchiveError(t, a.CheckID(route.AcceptedRoute, f.ID))
			if i == 1 {
				view.FinalizedID = f.ID
			}
			checkArchiveError(t, s.node.PublishSettlement(view))
			s.retention.SettlementRoute, s.retention.SignatureHistory, s.retention.SignatureArchives = d.route, 1, pair
			target, audit, err := s.signatureTarget(s.node.History(), node.SignatureProgress{}, 0, true)
			checkArchiveError(t, err)
			if audit || target.ID != view.FinalizedRecords[0].ID || target.Head.H != 2 {
				t.Fatal("maintenance must select H2")
			}
			changed, result := s.maintainSignatures(t.Context(), true)
			progress, err := s.node.SignatureProgress()
			checkArchiveError(t, err)
			if changed || progress.Through != 0 {
				t.Fatal("advanced signature retirement on conflicting mount")
			}
			for h := uint64(1); h <= 2; h++ {
				_, err := s.node.Records().InstalledRecord(h)
				checkArchiveError(t, err)
			}
			raw := restartAfterHalt(t, s, before, "", result)
			if !bytes.Contains(raw, []byte(d.pubs[i].AcceptedID.Hex())) || !bytes.Contains(raw, []byte(f.ID.Hex())) {
				t.Fatal("missing conflicting identities")
			}
		})
	}
	t.Run("unknown target", func(t *testing.T) {
		f := d.view.FinalizedRecords[0]
		f.ID[0] ^= 1
		_, err := recoveryarchive.Verify(t.Context(), d.s.image, d.route, pair[0].Root, f, d.s.node)
		if err == nil || !strings.Contains(err.Error(), "requested AcceptedID absent") || d.s.node.Halted() {
			t.Fatal("unauthenticated selector changed finality", err)
		}
	})
}

func (d archiveIntervals) checkSparseAudit(t *testing.T) {
	ctx := t.Context()
	client := d.signedNode(t)
	j, err := da.InstalledSignatureJournal(ctx, 3, 5, 1, client.image.Schedule, client.node.Records())
	checkArchiveError(t, err)
	id := common.Hash{1}
	a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: []byte{9}}
	client.proofConfig = proofverify.SignatureRoutes{{NetworkInstanceID: j.NetworkInstanceID, ProtocolVersion: j.ProtocolVersion, SignatureProofVersion: 1, ProgramID: id, VerifyingKeyID: id, FormatID: id, MaxProofBytes: 1}}
	client.proofVerifier = historyFixtureVerifier{j}
	mirror := serviceAtGenesis(t, d.source, "")
	checkArchiveError(t, mirror.bootstrap(ctx, d.history, 2))
	connectFinalityFixture(t, mirror, d.root, d.route)
	checkArchiveError(t, mirror.node.PublishSettlement(d.view))
	checkArchiveError(t, mirror.node.InstallSignatureRange(ctx, client.proofVerifier, &a, func(h uint64) (node.EvidenceHeight, error) {
		r, err := client.node.Records().InstalledReplay(h)
		checkArchiveError(t, err)
		b, err := client.node.ExportBundle(h)
		return node.EvidenceHeight{Record: r, Witness: b.Witness, Source: b.Source}, err
	}))
	checkArchiveError(t, mirror.node.InstallFinalizedRange(ctx, da.SettledManifests{d.pubs[1].Batches[0].Manifest}, nil, false))
	mirror.handlers(ctx, true)
	addr := peer.AddrInfo{ID: mirror.host.ID(), Addrs: mirror.host.Addrs()}
	checkArchiveError(t, client.host.Connect(ctx, addr))
	page, err := client.host.HistoryAvailability(ctx, addr.ID, p2p.AvailabilityRequest{Height: 3})
	checkArchiveError(t, err)
	if page.HasRawSignatures || page.SignatureRange.Start != 3 || page.SignatureRange.End != 5 || page.FinalizedRange.Start != 3 || page.FinalizedRange.End != 5 {
		t.Fatal("expected dual evidence over H3-H5")
	}
	for count, name := range []string{"no endpoints", "end only", "both endpoints"} {
		t.Run(name, func(t *testing.T) {
			if count > 0 {
				v := d.view
				v.FinalizedRecords = d.view.FinalizedRecords[2-count:]
				checkArchiveError(t, client.node.PublishSettlement(v))
			}
			cur, err := client.node.History().ArchiveCursorAt(ctx, 2)
			checkArchiveError(t, err)
			end, audit := client.replayArchive(ctx, addr.ID, cur, 5)
			t.Logf("same H3-H5 proof and Manifest, local endpoints=%d (newest first), audit through H%d, halt=%t, err=%v", count, end.Head.H, client.node.Halted(), audit)
			if audit != nil || end.Head != client.node.Head() || client.node.Halted() {
				t.Fatal("independent proof should permit a complete audit")
			}
		})
	}
}

func (d archiveIntervals) checkRotation(t *testing.T) {
	ctx := t.Context()
	img := d.s.image
	blobs := archiveBlobSource(t, d.root, "first", d.pubs[0])
	dir := t.TempDir()
	checkArchiveError(t, replay.Finalized(ctx, io.Discard, img, dir, d.history, "", false, d.pubs[:1], blobs))
	head, err := replay.Signed(ctx, img, dir, d.history, "", 5, true, nil)
	checkArchiveError(t, err)
	pin := os.Getenv("METIS_RECOVERY_APPROVAL")
	t.Setenv("METIS_RECOVERY_APPROVAL", "")
	n, err := node.OpenNode(dir, img)
	if err == nil {
		_ = n.Close()
		t.Fatal("control: unrotated unsigned prefix reopened after withdrawal")
	}
	t.Logf("unrotated restart after withdrawal: %v", err)
	if !strings.Contains(err.Error(), "approved finalized publication") {
		t.Fatal("unexpected control failure", err)
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", pin)
	c := &node.Coordinator{}
	n, err = c.Open(ctx, dir, img)
	checkArchiveError(t, err)
	checkArchiveError(t, n.PublishSettlement(d.view))
	f := d.view.FinalizedRecords[0]
	route, err := publication.ReadRoute(d.route, img)
	checkArchiveError(t, err)
	index, err := publication.ReadNativeOpening(filepath.Join(d.root, "accepted-finality"), f.ID, f.RegisteredID)
	checkArchiveError(t, err)
	trust := snapshot.Trust{Route: route.AcceptedRoute, RegisteredID: f.RegisteredID, AcceptedID: f.ID, HistoryVersion: f.HistoryVersion}
	job, err := n.History().PrepareStateRotation(ctx, trust, index.Registration, index.Target)
	checkArchiveError(t, err)
	defer func() { checkArchiveError(t, job.Close()) }()
	c.Lock()
	cleanup, err := n.PublishStateRotation(ctx, job)
	c.Unlock()
	checkArchiveError(t, err)
	checkArchiveError(t, cleanup())
	checkArchiveError(t, n.Close())
	n, err = node.OpenNode(dir, img)
	checkArchiveError(t, err)
	if _, imported := n.History().SnapshotHead(); imported || n.History().StateAnchor().H != 2 || n.Records().FirstRecord() != 1 || n.Head() != head {
		t.Fatal("unexpected retained history after rotation")
	}
	for h := uint64(1); h <= 5; h++ {
		_, err := n.Records().InstalledRecord(h)
		if (h <= 2 && !errors.Is(err, storage.ErrSignedRecordUnavailable)) || (h > 2 && err != nil) {
			t.Fatal("unexpected signed record availability", h, err)
		}
	}
	checkArchiveError(t, n.Close())
	t.Setenv("METIS_RECOVERY_APPROVAL", "")
	pubs, err := publication.VerifyFinalized(ctx, img, d.route, d.evidence, 5, d.pubs[1].AcceptedID, publication.ExactEndpoint)
	checkArchiveError(t, err)
	if pubs[0].AllowsUnsigned() || pubs[1].AllowsUnsigned() {
		t.Fatal("fixture still approved")
	}
	if n, err := node.OpenNode(dir, img); err == nil {
		_ = n.Close()
		t.Fatal("rotated unsigned history reopened without approval")
	} else if !strings.Contains(err.Error(), "approved finalized publication") {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := replay.Finalized(ctx, &out, img, dir, d.openings(t), "", true, pubs, blobs); err == nil || out.Len() != 0 || errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("reported unapproved replay progress or a false halt", out.String(), err)
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", pin)
	n, err = node.OpenNode(dir, img)
	checkArchiveError(t, err)
	if n.Head() != head || n.Halted() || !n.Recovered(2, f.ID) {
		t.Fatal("reapproval did not restore the unchanged signed suffix")
	}
	checkArchiveError(t, n.Close())
	t.Run("missing reference", func(t *testing.T) {
		// Leave H1 covered by an independent proof, but no signed row or
		// online authority at the rotation anchor H2.
		n, err := node.OpenNode(dir, img)
		checkArchiveError(t, err)
		d.installOfflineProof(t, n, 1)
		checkArchiveError(t, n.Close())
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		if cold, err := node.OpenNode(dir, img); err == nil {
			_ = cold.Close()
			t.Fatal("partial independent coverage reopened an unapproved prefix")
		} else if !strings.Contains(err.Error(), "approved finalized publication") {
			t.Fatal(err)
		}
		db, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", false)
		checkArchiveError(t, err)
		for _, key := range [][]byte{storage.SignatureReplayKey(2), storage.FinalizedReplayKey(2), storage.SignatureSidecarKey(2)} {
			if ok, err := db.Has(key); ok || err != nil {
				t.Fatal("unexpected H2 authority", key, err)
			}
		}
		if ok, err := db.Has(storage.AuthenticatedReplayKey(2)); !ok || err != nil {
			t.Fatal("missing initial H2 reference", err)
		}
		checkArchiveError(t, db.Delete(storage.AuthenticatedReplayKey(2)))
		checkArchiveError(t, db.SyncKeyValue())
		checkArchiveError(t, db.Close())
		if cold, err := node.OpenNode(dir, img); err == nil {
			_ = cold.Close()
			t.Fatal("reopened rotated history with no H2 authority")
		} else if !strings.Contains(err.Error(), "missing replay authentication at height 2") {
			t.Fatal(err)
		}
	})
}

func (d archiveIntervals) openings(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files, err := filepath.Glob(filepath.Join(d.history, "*.history.json"))
	checkArchiveError(t, err)
	for _, path := range files {
		raw, err := os.ReadFile(path)
		checkArchiveError(t, err)
		checkArchiveError(t, os.WriteFile(filepath.Join(dir, filepath.Base(path)), raw, 0600))
	}
	return dir
}

func (d archiveIntervals) installOfflineProof(t *testing.T, n *node.Node, end uint64) historyFixtureVerifier {
	t.Helper()
	j, err := da.InstalledSignatureJournal(t.Context(), 1, end, 1, d.s.image.Schedule, d.s.node.Records())
	checkArchiveError(t, err)
	id := common.Hash{1}
	proof := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: []byte{9}}
	v := historyFixtureVerifier{j}
	checkArchiveError(t, n.InstallSignatureRange(t.Context(), v, &proof, nil))
	return v
}

func (d archiveIntervals) checkOfflineProof(t *testing.T) {
	ctx, fixture := t.Context(), d.root
	approval, err := jsonfile.Read[map[string]json.RawMessage](filepath.Join(fixture, "recovery-approval.json"))
	checkArchiveError(t, err)
	approval["AllowSigning"] = json.RawMessage("false")
	raw, err := json.Marshal(approval)
	checkArchiveError(t, err)
	pin := filepath.Join(t.TempDir(), "observer.json")
	checkArchiveError(t, os.WriteFile(pin, raw, 0600))
	t.Setenv("METIS_RECOVERY_APPROVAL", pin)
	src := d.s
	head, err := src.node.Records().InstalledHeadAt(2)
	checkArchiveError(t, err)
	pubs, err := publication.VerifyFinalized(ctx, src.image, d.route, d.evidence, 5, d.pubs[1].AcceptedID, publication.ExactEndpoint)
	checkArchiveError(t, err)
	if !pubs[0].AllowsUnsigned() {
		t.Fatal("missing observer permission")
	}
	dir, history := t.TempDir(), d.openings(t)
	blobs := archiveBlobSource(t, fixture, "first", pubs[0])
	checkArchiveError(t, replay.Finalized(ctx, io.Discard, src.image, dir, history, "", false, pubs[:1], blobs))
	key, err := crypto.GenerateKey()
	checkArchiveError(t, err)
	open := func() *node.Node {
		n, err := node.OpenNode(dir, src.image)
		checkArchiveError(t, err)
		if !n.Recovered(2, pubs[0].AcceptedID) || n.Head() != head || n.Halted() {
			t.Fatal("offline prefix did not reopen")
		}
		return n
	}
	n := open()
	defer func() { _ = n.Close() }()
	// Derive the expected journals from the original signed source. The
	// destination only receives the approved observer replay and these proofs.
	for _, end := range []uint64{0, 1, 2} {
		if end > 0 {
			v := d.installOfflineProof(t, n, end)
			checkArchiveError(t, n.Close())
			n = open()
			retained, err := n.History().SignatureEvidence(end)
			checkArchiveError(t, err)
			if retained == nil {
				t.Fatal("missing installed proof")
			}
			checkArchiveError(t, v.Verify(ctx, v.journal, retained))
		}
		for h := uint64(1); h <= 2; h++ {
			if _, err := n.Records().InstalledRecord(h); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
				t.Fatal("unexpected signature availability", h, err)
			}
			sig, fin, err := n.History().EvidenceCoverage(h)
			checkArchiveError(t, err)
			if fin.End != 0 || (h <= end && sig.End != end) || (h > end && sig.End != 0) {
				t.Fatal("unexpected online evidence", sig, fin)
			}
		}
		signer, err := testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
		checkArchiveError(t, err)
		result := n.CheckSigningHistory(signer)
		retired := signer.RetiredThrough()
		checkArchiveError(t, signer.Close())
		t.Logf("offline unsigned H2 reopened; independent proof through H%d, retirement H%d, journal=%v", end, retired, result)
		if (end == 2) != (result == nil) || retired != 0 || n.Halted() {
			t.Fatal("unexpected offline signing authority")
		}
		if result != nil && !strings.Contains(result.Error(), "signer") {
			t.Fatal("unrelated error", result)
		}
		checkArchiveError(t, n.Close())
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		if end == 2 {
			n = open()
			checkArchiveError(t, n.Close())
		} else if cold, err := node.OpenNode(dir, src.image); err == nil {
			_ = cold.Close()
			t.Fatal("partial independent coverage reopened an unapproved prefix")
		} else if !strings.Contains(err.Error(), "approved finalized publication") {
			t.Fatal(err)
		}
		t.Setenv("METIS_RECOVERY_APPROVAL", pin)
		n = open()
	}
}
