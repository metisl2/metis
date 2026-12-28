package noderun

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/internal/testsettlement"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestIndependentSignatureArchiveRecovery(t *testing.T) {
	t.Parallel()
	src := serviceAtGenesis(t, testGenesis, "")
	img := src.image
	archiveFile, err := os.Open(validatorRotationHistory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archiveFile.Close() }()
	var history struct {
		Steps []struct{ Record, RetiredResultSignature hexutil.Bytes }
	}
	if err := json.NewDecoder(archiveFile).Decode(&history); err != nil {
		t.Fatal(err)
	}
	var prefix [][]byte
	for _, step := range history.Steps[:2] {
		if err := src.node.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
		prefix = append(prefix, step.Record)
	}
	head := src.node.Head()
	reveals, err := protocol.DecodeRecord(prefix[1])
	if err != nil || len(reveals.KeyRevealWitnesses) != 3 {
		t.Fatal("rotation fixture", err)
	}
	successor, err := protocol.DecodeRecord(history.Steps[2].Record)
	if err != nil {
		t.Fatal(err)
	}
	m, blobs, err := da.BuildBatch(prefix, img.Schedule, img.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := m.ID()
	if err != nil {
		t.Fatal(err)
	}
	hashes, err := da.BlobHashes(blobs)
	if err != nil {
		t.Fatal(err)
	}
	box, err := src.node.InstalledOutbox(head)
	if err != nil {
		t.Fatal(err)
	}
	// The Accepted record carries the commitment to the settled Batches, not a Batch's ID.
	commitment, err := da.SettledManifests{m}.ID()
	if err != nil {
		t.Fatal(err)
	}
	b := publication.Settlement{Accepted: checkpoint.VerifiedAccepted{StateAnchor: head.Anchor(box), BatchCommitment: commitment}, Batches: []publication.Batch{{BatchID: id, Manifest: m, BlobVersionedHashes: hashes}}}
	encoded, err := m.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	pair := []da.RecoveryArchive{{FailureDomain: "east", Root: t.TempDir()}, {FailureDomain: "west", Root: t.TempDir()}}
	if err := da.CheckRecoveryDomains(pair); err != nil {
		t.Fatal(err)
	}
	if err := da.CheckRecoveryDomains([]da.RecoveryArchive{pair[0], {FailureDomain: "west", Root: pair[0].Root}}); err == nil {
		t.Fatal("alias accepted")
	}
	if err := da.CheckRecoveryDomains([]da.RecoveryArchive{pair[0], {FailureDomain: "east", Root: pair[1].Root}}); err == nil {
		t.Fatal("duplicate failure domain")
	}
	put := func(root, key string, raw []byte) {
		t.Helper()
		name := filepath.Join(root, key)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifestKey := dastore.ManifestKey(m.NetworkInstanceID, id)
	put(pair[0].Root, manifestKey, encoded)
	for i := range blobs {
		put(pair[1].Root, dastore.BlobKey(m.NetworkInstanceID, id, i), blobs[i][:])
	}
	recover := func(root string) error {
		t.Helper()
		dir := t.TempDir()
		if err := img.Install(dir); err != nil {
			t.Fatal(err)
		}
		n, err := node.OpenNodeContext(t.Context(), dir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		if evidence, err := recoveryarchive.RestoreSettlement(t.Context(), img, root, n, b); err != nil {
			return err
		} else if evidence != nil {
			t.Fatal("unverified publication received History recovery authority")
		}
		if missing, err := src.node.History().CompareRecovered(t.Context(), n.History(), da.SettledManifests{m}); err != nil || len(missing) != 0 {
			t.Fatal("independent comparison", err)
		}
		logCount := 0
		for h := uint64(1); h <= head.H; h++ {
			want, err := src.node.Records().InstalledHeadAt(h)
			if err != nil {
				t.Fatal(err)
			}
			got, err := n.Records().InstalledHeadAt(h)
			if err != nil || got != want {
				t.Fatalf("recovered head H%d: %v", h, err)
			}
			if _, err := n.Records().InstalledRecord(h); !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
				t.Fatalf("unexpected raw signatures at H%d: %v", h, err)
			}
			header := src.node.GetHeader(want.ExecutionHash, want.E)
			wantReceipts, _, err := src.node.ExecutionChain().BlockReceipts(header)
			if err != nil {
				t.Fatal(err)
			}
			gotReceipts, _, err := n.ExecutionChain().BlockReceipts(header)
			if err != nil || !reflect.DeepEqual(gotReceipts, wantReceipts) {
				t.Fatalf("receipt or log differs at H%d: %v", h, err)
			}
			for _, r := range gotReceipts {
				logCount += len(r.Logs)
			}
		}
		if logCount == 0 {
			t.Fatal("rotation history must exercise nonempty logs")
		}
		if missing, err := n.History().MissingReplayPublicKeys(); err != nil || len(missing) != 0 {
			t.Fatal("incomplete registered keys", missing, err)
		}
		for _, w := range reveals.KeyRevealWitnesses {
			key, err := n.PublicKey(protocol.KeyRecord{KeyID: w.Reveal.KeyID, Algorithm: w.Reveal.Algorithm})
			if err != nil || !bytes.Equal(key, w.PublicKey) {
				t.Fatal("rotated opening", err)
			}
			if _, found := n.KeyRevealSidecar(w.Reveal); found {
				t.Fatal("DA carried raw PoP")
			}
		}
		// This next-height check uses only the result header and signature.
		// Its Validator opening must already have been recovered from the DA.
		if err := n.ObserveNextHeader(protocol.SignedHeader{Header: successor.Header, Signature: protocol.NativeSignature(history.Steps[2].RetiredResultSignature)}, nil); !errors.Is(err, protocol.ErrInvalidSignatureValues) {
			t.Fatal("retired Validator signature", err)
		}
		if err := n.ObserveNextHeader(protocol.SignedHeader{Header: successor.Header, Signature: successor.Signature}, nil); err != nil {
			t.Fatal("current Validator signature", err)
		}
		if err := n.Import(t.Context(), history.Steps[2].Record); err != nil || n.Head().H != head.H+1 {
			t.Fatal("native successor after DA recovery", err)
		}
		return nil
	}
	for i, a := range pair {
		err := recover(a.Root)
		gap, ok := errors.AsType[*settled.Gap](err)
		if !ok || gap.Height != m.StartHeight || gap.BatchID != id || !errors.Is(err, os.ErrNotExist) ||
			(i == 0 && (gap.BlobIndex == nil || *gap.BlobIndex != 0)) || (i == 1 && gap.BlobIndex != nil) {
			t.Errorf("mount %d must report its own missing material: %v", i, err)
		}
	}
	wrong := bytes.Clone(encoded)
	wrong[len(wrong)-1] ^= 1
	put(pair[1].Root, manifestKey, wrong)
	if err := recover(pair[1].Root); err == nil {
		t.Fatal("wrong manifest accepted")
	} else if gap, ok := errors.AsType[*settled.Gap](err); !ok || gap.Height != m.StartHeight || gap.BatchID != id || gap.BlobIndex != nil || !strings.Contains(gap.Error(), "archived manifest differs") {
		t.Errorf("wrong manifest position: %v", err)
	}
	put(pair[1].Root, manifestKey, encoded)
	for i := range blobs {
		put(pair[0].Root, dastore.BlobKey(m.NetworkInstanceID, id, i), blobs[i][:])
	}
	for _, a := range pair {
		if err := recover(a.Root); err != nil {
			t.Fatal(err)
		}
	}
	blobs[0][100] ^= 1
	put(pair[1].Root, dastore.BlobKey(m.NetworkInstanceID, id, 0), blobs[0][:])
	err = recover(pair[1].Root)
	if gap, ok := errors.AsType[*settled.Gap](err); !ok || gap.Height != m.StartHeight || gap.BatchID != id || gap.BlobIndex == nil || *gap.BlobIndex != 0 || !errors.Is(err, da.ErrBlobMismatch) {
		t.Fatal("corrupt blob position or cause lost", err)
	}
	f := protocol.FinalizedRange{BatchCommitment: commitment, Head: head.BlockAnchor(), Outbox: &box}
	if _, err := recoveryarchive.VerifyPair(t.Context(), img, "missing-route", pair, f, src.node.History(), src.node.HaltFromRecovery); err == nil {
		t.Fatal("unauthenticated publication accepted")
	}
}

// Run with a two-range settlement fixture produced by tools/da. The publication
// evidence and Blob files are read-only inputs; all deletion uses fresh stores.
func TestFinalizedArchiveMaintenance(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires archived two-range settlement fixture")
	}

	ctx := t.Context()
	route := filepath.Join(fixture, "route.json")
	source := filepath.Join(fixture, "source")
	s := serviceAtGenesis(t, source, "")
	history := filepath.Join(fixture, "history")
	s.handlers(ctx, true)
	if err := s.bootstrap(ctx, history, 5); err != nil {
		t.Fatal(err)
	}
	tail, err := jsonfile.Read[publication.Settlement](filepath.Join(fixture, "next.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(fixture, "publication-evidence-next")
	batches, err := publication.VerifyFinalized(ctx, s.image, route, evidence, tail.Accepted.H, tail.AcceptedID, publication.ExactEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("archive prefix and exact replay target", func(t *testing.T) {
		if len(batches) != 2 || batches[0].Accepted.H != 2 || batches[1].Accepted.H != 5 {
			t.Fatal("expected two finalized ranges ending at H2 and H5")
		}
		id := batches[0].AcceptedID
		if _, err := publication.VerifyFinalized(ctx, s.image, route, evidence, 2, id, publication.ExactEndpoint); err == nil {
			t.Fatal("exact replay accepted a different terminal AcceptedID")
		}
		prefix, err := publication.VerifyFinalized(ctx, s.image, route, evidence, 2, id, publication.FinalizedPrefix)
		if err != nil || len(prefix) != 1 || !prefix[0].Finalized() || prefix[0].AcceptedID != id || prefix[0].Accepted != batches[0].Accepted {
			t.Fatal("archive failed to authenticate the original H2 endpoint under H5", err)
		}
		fullProof, err := batches[0].FinalizedEvidence()
		if err != nil {
			t.Fatal(err)
		}
		prefixProof, err := prefix[0].FinalizedEvidence()
		if err != nil || fullProof.Target() != prefixProof.Target() || fullProof.SameProof(prefixProof) {
			t.Fatal("independent verifications of the same target must stay isolated", err)
		}
		noBlob := func(publication.Batch, int) (da.MatchedBlob, error) {
			t.Fatal("read a Blob before checking the recovery proof")
			return da.MatchedBlob{}, nil
		}
		if _, gap := settled.Restore(ctx, s.image, s.node, "", "", prefix[0], fullProof, noBlob); gap == nil || gap.Height != 2 || !strings.Contains(gap.Error(), "history recovery differs") {
			t.Fatal("mixed independent verification results", gap)
		}
		if _, err := publication.VerifyFinalized(ctx, s.image, route, evidence, 2, tail.AcceptedID, publication.FinalizedPrefix); err == nil {
			t.Fatal("archive matched the wrong AcceptedID at H2")
		}
	})
	t.Run("finalized replay overlap", func(t *testing.T) {
		checkFinalizedOverlap(t, s, fixture, batches)
	})
	instance, facts := testsettlement.ArchiveFacts(t, fixture, batches)
	if err := s.node.PublishSettlement(protocol.SettlementFacts{Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID, Instance: instance, Finalized: &tail.Accepted.BlockAnchor, FinalizedID: tail.AcceptedID, FinalizedRecords: facts}); err != nil {
		t.Fatal(err)
	}
	pair := testsettlement.ArchivePair(t, fixture, batches)
	initial := batches[0].Batches[0]
	withheld := filepath.Join(pair[1].Root, dastore.BlobKey(initial.Manifest.NetworkInstanceID, initial.BatchID, 0))
	complete, err := os.ReadFile(withheld)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(withheld); err != nil {
		t.Fatal(err)
	}
	// Exercise the standalone role path and its independently durable signer DB.
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(s.dataDir, "signer-rotation")
	s.signerJournal = journal
	s.signer, err = testkeys.Open(journal, key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.signer.Close() })
	s.history = nil
	s.retention.SignatureArchives, s.retention.SettlementRoute, s.retention.SignatureHistory = pair, route, 1
	if _, err := s.maintainSignatures(ctx, true); err == nil {
		t.Fatal("one complete archive authorized deletion")
	}
	if _, err := s.node.Records().InstalledRecord(1); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(withheld, complete, 0600); err != nil {
		t.Fatal(err)
	}
	wrong := facts[0]
	wrong.Head.ExecutionRoot[0] ^= 1
	if _, err := recoveryarchive.VerifyPair(ctx, s.image, route, pair, wrong, s.node.History(), s.node.HaltFromRecovery); err == nil || !strings.Contains(err.Error(), "different Accepted endpoint") {
		t.Fatal("substituted finalized state root", err)
	}
	recovered, err := recoveryarchive.VerifyPair(ctx, s.image, route, pair, facts[0], s.node.History(), s.node.HaltFromRecovery)
	if err != nil || recovered.Evidence == nil || len(recovered.Anchors) != 0 {
		t.Fatal("independent archives failed to transfer verified evidence", err)
	}
	for i, fact := range facts {
		original, err := recovered.Evidence.Interval(s.image, fact.ID)
		if err != nil || original.Accepted != batches[i].Accepted {
			t.Fatal("mismatched authenticated archive target", fact.ID)
		}
		original.Manifests[0].StartHeight++
		again, err := recovered.Evidence.Interval(s.image, fact.ID)
		if err != nil || again.Manifests[0] != batches[i].Batches[0].Manifest {
			t.Fatal("verified interval aliases caller-owned manifests", err)
		}
	}
	if _, err := recovered.Evidence.Interval(s.image, common.Hash{99}); err == nil {
		t.Fatal("reused evidence for wrong Accepted ID")
	}
	if changed, err := s.maintainSignatures(ctx, true); err != nil || !changed {
		t.Fatal("complete archives", changed, err)
	}
	p, err := s.node.SignatureProgress()
	if err != nil || p.Through != batches[0].Accepted.H || p.RemovedSidecars != p.Through {
		t.Fatal(p, err)
	}
	if s.signer.RetiredThrough() != p.Through {
		t.Fatal("signer retirement differs from eligible settlement range")
	}
	if err := s.signer.Close(); err != nil {
		t.Fatal(err)
	}
	s.signer, err = testkeys.Open(journal, key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.node.CheckSigningHistory(s.signer); err != nil {
		t.Fatal("restart after CL pruning", err)
	}
	if _, err := s.node.Records().InstalledRecord(5); err != nil {
		t.Fatal("window lost", err)
	}
	if err := os.Remove(withheld); err != nil {
		t.Fatal(err)
	}
	if _, err := s.maintainSignatures(ctx, true); err == nil {
		t.Fatal("lost redundancy undetected")
	}
	// The Submitter owns a separate copy. Withhold a Blob again before
	// authorizing its release; the persisted CL watermark alone is insufficient.
	preparedDir := filepath.Join(t.TempDir(), "prepared")
	if err := os.CopyFS(preparedDir, os.DirFS(filepath.Join(fixture, "archive"))); err != nil {
		t.Fatal(err)
	}
	prepared, err := da.OpenArchive(preparedDir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = prepared.Close() }()
	mounts := filepath.Join(t.TempDir(), "mounts.json")
	roots, err := json.Marshal(pair)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mounts, roots, 0600); err != nil {
		t.Fatal(err)
	}
	first := batches[0].Batches[0].BatchID
	if err := recoveryarchive.ReleasePrepared(ctx, s.image, s.node, prepared, route, mounts, first, 1, nil); err == nil {
		t.Fatal("missing replica released Submitter witness")
	}
	if _, err := prepared.PreparedInput(first, 1, da.SignatureInput); err != nil {
		t.Fatal("failed release lost witness", err)
	}
	s.retention.SignatureHistory = 0
	if changed, err := s.maintainSignatures(ctx, true); err == nil || changed {
		t.Fatal("advanced while earlier Batch lacked redundancy", changed, err)
	}
	if err := os.WriteFile(withheld, complete, 0600); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.maintainSignatures(ctx, true); err != nil || !changed {
		t.Fatal("second finalized settlement range", changed, err)
	}
	p, err = s.node.SignatureProgress()
	if err != nil || p.Through != tail.Accepted.H || p.AcceptedID != tail.AcceptedID || p.RemovedSidecars != p.Through || s.signer.RetiredThrough() != p.Through {
		t.Fatal("incomplete retirement across settlement ranges", p, err)
	}
	if _, err := s.node.Records().InstalledRecord(p.Through); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("last sidecar still available", err)
	}
	if err := recoveryarchive.ReleasePrepared(ctx, s.image, s.node, prepared, route, mounts, first, 1, nil); err != nil {
		t.Fatal("release completed Submitter duty", err)
	}
	if _, err := prepared.PreparedInput(first, 1, da.SignatureInput); !errors.Is(err, da.ErrPreparedInputReleased) {
		t.Fatal("released Submitter signature still served", err)
	}
	if _, err := prepared.Blob(first, 0); err != nil {
		t.Fatal("release lost durable Blob", err)
	}
	for i, settled := range batches {
		b := settled.Batches[0]
		receipt, err := s.node.History().SignatureArchiveReceipt(settled.Accepted.BatchCommitment)
		if err != nil || receipt == nil || receipt.BatchCommitment != settled.Accepted.BatchCommitment || receipt.AcceptedID != facts[i].ID || receipt.StartHeight != b.Manifest.StartHeight || receipt.EndHeight != b.Manifest.EndHeight || receipt.FailureDomains != [2]string{"a", "b"} {
			t.Fatal("lost independent coverage record", receipt, err)
		}
	}
	t.Logf("Through H%d, %d sidecars, %d logical bytes; last CL and signer compaction file deltas %+d and %+d bytes", p.Through, p.RemovedSidecars, p.ReleasedBytes, s.lastSignatureDiskDelta, s.lastSignerDiskDelta)

}

func checkFinalizedOverlap(t *testing.T, s *service, fixture string, publications []publication.Settlement) {
	ctx := t.Context()
	dst, history := t.TempDir(), filepath.Join(fixture, "history")
	// Match signed H1-H2 to the first finalized settlement. A missing Blob
	// must allow the same destination to be retried.
	if _, err := replay.Signed(ctx, s.image, dst, history, history, 2, false, nil); err != nil {
		t.Fatal(err)
	}
	resume := func(p []publication.Settlement, sources replay.BlobSources) error {
		return replay.Finalized(ctx, io.Discard, s.image, dst, history, "", true, p, sources)
	}
	if err := resume(publications, replay.BlobSources{}); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatalf("missing evidence: %v", err)
	}
	source := func(name string, p publication.Settlement) replay.BlobSources {
		t.Helper()
		blob, err := os.ReadFile(filepath.Join(fixture, name+".blobs"))
		if err != nil || len(blob) != len(kzg4844.Blob{}) {
			t.Fatalf("expected one %s Blob: %v", name, err)
		}
		index := p.Batches[0].BeaconBlobs[0][0].Index
		data := make([]hexutil.Bytes, index+1)
		data[index] = blob
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string][]hexutil.Bytes{"data": data})
		}))
		t.Cleanup(server.Close)
		return replay.BlobSources{Beacon: []l1source.Reference{{BeaconURL: server.URL}}}
	}
	if err := resume(publications[:1], source("first", publications[0])); err != nil {
		t.Fatal(err)
	}
	cursor := filepath.Join(dst, "genesis", "da-replay-checkpoint.json")
	before, err := os.ReadFile(cursor)
	if err != nil {
		t.Fatal(err)
	}

	// The fork's signer only sees the independently verified native prefix.
	fork := t.TempDir()
	if _, err := replay.Signed(ctx, s.image, fork, history, history, 2, false, nil); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(fork, s.image)
	if err != nil {
		t.Fatal(err)
	}
	anchor, _ := n.PublishedL1Anchor()
	facts := l1source.ArchivedFacts{anchor.Finality: anchor}
	v, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 2).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	clock := nativeSigningClock(n.Head().Time + 1)
	raw, err := n.Produce(ctx, &clock, v, seq, protocol.Quote{BidGwei: 30})
	if err = errors.Join(err, v.Close(), seq.Close(), n.Close()); err != nil {
		t.Fatal(err)
	}
	n, err = node.OpenNode(dst, s.image)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Import(ctx, raw); err != nil {
		t.Fatal(err)
	}
	local := n.Head()
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	official, err := s.node.Records().InstalledHeadAt(3)
	if err != nil || local.H != 3 || local.BlockID == official.BlockID {
		t.Fatalf("expected two distinct H3 records: %v", err)
	}
	err = resume(publications, source("next", publications[1]))
	gap, ok := errors.AsType[*settled.Gap](err)
	if !errors.Is(err, consensus.ErrSafetyHalt) || !ok || gap.Height != 3 || gap.BatchID != publications[1].Batches[0].BatchID {
		t.Fatalf("expected a finalized conflict at H3: %v", err)
	}
	if after, err := os.ReadFile(cursor); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("changed the H2 replay cursor: %v", err)
	}
	db, err := pebble.New(filepath.Join(dst, "genesis", "cl"), 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := storage.ReadConflictEvidence(db)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []common.Hash{local.BlockID, official.BlockID, gap.BatchID, publications[1].AcceptedID} {
		if !bytes.Contains(evidence, []byte(id.Hex())) {
			t.Fatalf("missing conflict identity %s", id)
		}
	}
	reopened, err := node.OpenNode(dst, s.image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if !reopened.Halted() || reopened.Head() != local {
		t.Fatal("lost the halt or replaced the local signed head")
	}
}

// A settlement of two Batches is restored from an archive as a whole: both
// Batches in order, to the endpoint of the Accepted record.
func TestArchiveRecoveryOfSeveralBatches(t *testing.T) {
	t.Parallel()
	src := serviceAtGenesis(t, testGenesis, "")
	img := src.image
	records := testarchive.Records(t, validatorRotationHistory)
	root := t.TempDir()
	var batches []publication.Batch
	var settled da.SettledManifests
	for _, raw := range records[:2] {
		if err := src.node.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		m, blobs, err := da.BuildBatch([][]byte{raw}, img.Schedule, img.GenesisAnchorRoot(), nil)
		if err != nil {
			t.Fatal(err)
		}
		id, err := m.ID()
		if err != nil {
			t.Fatal(err)
		}
		hashes, err := da.BlobHashes(blobs)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := m.ABIEncode()
		if err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{dastore.ManifestKey(m.NetworkInstanceID, id): encoded}
		for i := range blobs {
			files[dastore.BlobKey(m.NetworkInstanceID, id, i)] = blobs[i][:]
		}
		for key, raw := range files {
			name := filepath.Join(root, key)
			if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(name, raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		batches = append(batches, publication.Batch{BatchID: id, Manifest: m, BlobVersionedHashes: hashes})
		settled = append(settled, m)
	}
	head := src.node.Head()
	box, err := src.node.InstalledOutbox(head)
	if err != nil {
		t.Fatal(err)
	}
	commitment, err := settled.ID()
	if err != nil || settled.Check() != nil || commitment == batches[0].BatchID || commitment == batches[1].BatchID {
		t.Fatal("settlement commitment", err)
	}
	restore := func(s publication.Settlement) (protocol.Head, error) {
		t.Helper()
		dir := t.TempDir()
		if err := img.Install(dir); err != nil {
			t.Fatal(err)
		}
		n, err := node.OpenNodeContext(t.Context(), dir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		_, err = recoveryarchive.RestoreSettlement(t.Context(), img, root, n, s)
		return n.Head(), err
	}
	accepted := checkpoint.VerifiedAccepted{StateAnchor: head.Anchor(box), BatchCommitment: commitment}
	if got, err := restore(publication.Settlement{Accepted: accepted, Batches: batches}); err != nil || got != head {
		t.Fatal("two Batches of one settlement", got, err)
	}
	if _, err := restore(publication.Settlement{Accepted: accepted, Batches: batches[:1]}); err == nil {
		t.Fatal("a settlement restored without its second Batch")
	}
	if _, err := restore(publication.Settlement{Accepted: accepted, Batches: []publication.Batch{batches[1], batches[0]}}); err == nil {
		t.Fatal("a settlement restored with its Batches out of order")
	}
	// The same history reaches the same head from either grouping; only the
	// Accepted record says which Batches settle together.
	first, err := src.node.Records().InstalledHeadAt(1)
	if err != nil {
		t.Fatal(err)
	}
	firstBox, err := src.node.InstalledOutbox(first)
	if err != nil {
		t.Fatal(err)
	}
	alone, _ := da.BatchCommitment([]common.Hash{batches[0].BatchID})
	if got, err := restore(publication.Settlement{Accepted: checkpoint.VerifiedAccepted{StateAnchor: first.Anchor(firstBox), BatchCommitment: alone}, Batches: batches[:1]}); err != nil || got != first {
		t.Fatal("first Batch settled alone", got, err)
	}
}

// A recorded devnet run whose Accepted history holds a settlement of several
// Batches, taken from its L1 evidence through recovery from two archives to
// signature reclamation. METIS_SETTLEMENTS_FIXTURE is the run's work directory
// and METIS_SETTLEMENTS_TARGET the name of its last acceptance.
func TestFinalizedArchiveMaintenanceOfSeveralBatches(t *testing.T) {
	fixture, target := os.Getenv("METIS_SETTLEMENTS_FIXTURE"), os.Getenv("METIS_SETTLEMENTS_TARGET")
	if fixture == "" || target == "" {
		t.Skip("requires an archived run with a settlement of several Batches")
	}

	ctx := t.Context()
	route := filepath.Join(fixture, "route.json")
	history := filepath.Join(fixture, "history")
	s := serviceAtGenesis(t, filepath.Join(fixture, "source"), "")
	s.handlers(ctx, true)
	tail, err := jsonfile.Read[publication.Settlement](filepath.Join(fixture, target+".verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.bootstrap(ctx, history, tail.Accepted.H); err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(fixture, "publication-evidence-"+target)
	settlements, err := publication.VerifyFinalized(ctx, s.image, route, evidence, tail.Accepted.H, tail.AcceptedID, publication.ExactEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := jsonfile.Read[struct{ Instance common.Hash }](route)
	if err != nil {
		t.Fatal(err)
	}
	// The Blobs of each Batch, as the run prepared them.
	prepared, err := filepath.Glob(filepath.Join(fixture, "*.batch.json"))
	if err != nil {
		t.Fatal(err)
	}
	blobFiles := make(map[common.Hash]string)
	for _, name := range prepared {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		var b struct{ ID common.Hash }
		if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&b); err != nil {
			continue
		}
		blobFiles[b.ID] = strings.TrimSuffix(name, ".batch.json") + ".blobs"
	}
	pair := []da.RecoveryArchive{{FailureDomain: "a", Root: t.TempDir()}, {FailureDomain: "b", Root: t.TempDir()}}
	var facts []protocol.FinalizedRange
	var several *publication.Settlement
	var withheld string
	var complete []byte
	for i := range settlements {
		b := &settlements[i]
		checkpoint, err := jsonfile.Read[struct {
			Checkpoint struct {
				ID           common.Hash
				Registration struct{ HistoryVersion protocol.HistoryVersion }
			}
		}](filepath.Join(fixture, "window", "accepted-"+b.AcceptedID.Hex()+".json"))
		if err != nil {
			t.Fatal(err)
		}
		facts = append(facts, protocol.FinalizedRange{Head: b.Accepted.BlockAnchor, BatchCommitment: b.Accepted.BatchCommitment, ID: b.AcceptedID, RegisteredID: checkpoint.Checkpoint.ID, HistoryVersion: checkpoint.Checkpoint.Registration.HistoryVersion, Outbox: &b.Accepted.Outbox})
		if len(b.Batches) > 1 && several == nil {
			several = b
		}
		for j, member := range b.Batches {
			data, err := os.ReadFile(blobFiles[member.BatchID])
			if err != nil {
				t.Fatal("Blobs of Batch", member.BatchID, err)
			}
			const size = len(kzg4844.Blob{})
			if len(data) != size*len(member.BlobVersionedHashes) {
				t.Fatal("wrong fixture blob count")
			}
			raw, err := member.Manifest.ABIEncode()
			if err != nil {
				t.Fatal(err)
			}
			for k, a := range pair {
				manifest := filepath.Join(a.Root, dastore.ManifestKey(member.Manifest.NetworkInstanceID, member.BatchID))
				if err := os.MkdirAll(filepath.Join(filepath.Dir(manifest), "blobs"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(manifest, raw, 0600); err != nil {
					t.Fatal(err)
				}
				for n := range member.BlobVersionedHashes {
					path := filepath.Join(a.Root, dastore.BlobKey(member.Manifest.NetworkInstanceID, member.BatchID, n))
					value := data[n*size : (n+1)*size]
					// One archive lacks a Blob of the last Batch of the settlement of several.
					if k == 1 && several == b && j == len(b.Batches)-1 && n == 0 {
						withheld, complete = path, value
						continue
					}
					if err := os.WriteFile(path, value, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
	if several == nil {
		t.Fatal("the run has no settlement of several Batches")
	}
	for _, a := range pair {
		if err := os.CopyFS(filepath.Join(a.Root, "finality"), os.DirFS(evidence)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(a.Root, "history")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("DA recovery must have no native History", err)
		}
	}
	if err := s.node.PublishSettlement(protocol.SettlementFacts{Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID, Instance: deployment.Instance, Finalized: &tail.Accepted.BlockAnchor, FinalizedID: tail.AcceptedID, FinalizedRecords: facts}); err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	// Retirement measures the journal's directory; an unset one is the working directory.
	s.signerJournal = filepath.Join(s.dataDir, "signer")
	s.signer, err = testkeys.Open(s.signerJournal, key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.signer.Close() })
	s.history = nil
	s.retention.SignatureArchives, s.retention.SettlementRoute, s.retention.SignatureHistory = pair, route, 0

	// Reclamation advances one settlement at a time. With a Blob of the last
	// Batch missing from one archive it stops in front of the whole settlement,
	// and none of its Batches is released.
	first := several.Batches[0].Manifest.StartHeight
	for {
		p, err := s.node.SignatureProgress()
		if err != nil {
			t.Fatal(err)
		}
		if p.Through+1 >= first {
			break
		}
		if changed, err := s.maintainSignatures(ctx, true); err != nil || !changed {
			t.Fatal("settlement before the one of several Batches", changed, err)
		}
	}
	if changed, err := s.maintainSignatures(ctx, true); err == nil || changed {
		t.Fatal("one complete archive authorized deletion", changed)
	}
	p, err := s.node.SignatureProgress()
	if err != nil || p.Through != first-1 {
		t.Fatal("progress entered the settlement", p, err)
	}
	for h := first; h <= several.Accepted.H; h++ {
		if _, err := s.node.Records().InstalledRecord(h); err != nil {
			t.Fatal("signatures released at height", h, err)
		}
	}
	if err := os.WriteFile(withheld, complete, 0600); err != nil {
		t.Fatal(err)
	}
	for p.Through < tail.Accepted.H {
		if changed, err := s.maintainSignatures(ctx, true); err != nil || !changed {
			t.Fatal("complete archives", changed, err)
		}
		if p, err = s.node.SignatureProgress(); err != nil {
			t.Fatal(err)
		}
		for _, b := range settlements {
			if p.Through >= b.Batches[0].Manifest.StartHeight && p.Through < b.Accepted.H {
				t.Fatal("progress rests inside a settlement", p.Through)
			}
		}
	}
	for h := uint64(1); h <= tail.Accepted.H; h++ {
		if _, err := s.node.Records().InstalledRecord(h); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
			t.Fatal("native signatures retained at height", h, err)
		}
	}
	if s.signer.RetiredThrough() != tail.Accepted.H {
		t.Fatal("signer retirement", s.signer.RetiredThrough())
	}
	for i, b := range settlements {
		receipt, err := s.node.History().SignatureArchiveReceipt(b.Accepted.BatchCommitment)
		if err != nil || receipt == nil || receipt.AcceptedID != facts[i].ID || receipt.StartHeight != b.Batches[0].Manifest.StartHeight || receipt.EndHeight != b.Accepted.H || receipt.FailureDomains != [2]string{"a", "b"} {
			t.Fatal("receipt of settlement", i, receipt, err)
		}
	}
	// The Batches of the settlement have one receipt, under its commitment.
	for _, member := range several.Batches {
		if receipt, err := s.node.History().SignatureArchiveReceipt(member.BatchID); err != nil || receipt != nil {
			t.Fatal("a Batch of the settlement has its own receipt", err)
		}
	}
	t.Logf("settlements=%d, Batches of the settlement of several=%d (H%d..H%d), released through H%d, sidecars=%d, bytes=%d", len(settlements), len(several.Batches), first, several.Accepted.H, p.Through, p.RemovedSidecars, p.ReleasedBytes)
}
