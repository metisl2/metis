package noderun

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestIndependentSignatureArchiveRecovery(t *testing.T) {
	t.Chdir("../..")
	src := serviceAtGenesis(t, "spec/genesis", "")
	img := src.image
	archiveFile, err := os.Open("spec/testvectors/requests/TestOperatorRotation.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archiveFile.Close() }()
	z, err := gzip.NewReader(archiveFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = z.Close() }()
	var history struct {
		Steps []struct{ Record, RetiredResultSignature hexutil.Bytes }
	}
	if err := json.NewDecoder(z).Decode(&history); err != nil {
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
	m, blobs, err := da.BuildBatch(prefix, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain))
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
	b := l1sync.BatchPublication{Manifest: m, Accepted: checkpoint.VerifiedAccepted{Head: head, BatchID: id, Outbox: box}, BlobVersionedHashes: hashes}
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
		if err := recoveryarchive.RestoreBatch(t.Context(), img, root, n, b); err != nil {
			return err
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
	for _, a := range pair {
		if err := recover(a.Root); err == nil {
			t.Fatal("pooled complementary archives")
		}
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
	if err := recover(pair[1].Root); err == nil {
		t.Fatal("corrupt blob accepted")
	}
	f := protocol.FinalizedRange{BatchID: id, Head: head, Outbox: &box}
	if _, err := recoveryarchive.Verify(t.Context(), img, "missing-route", pair[0].Root, f); err == nil {
		t.Fatal("unauthenticated publication accepted")
	}
}

// Run with a Fulu/Gloas settlement fixture produced by tools/da. The publication
// evidence and Blob files are read-only inputs; all deletion uses fresh stores.
func TestFinalizedArchiveMaintenance(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires archived Fulu/Gloas settlement fixture")
	}
	t.Chdir("../..")
	ctx := t.Context()
	route := filepath.Join(fixture, "route.json")
	source := filepath.Join(fixture, "source")
	s := serviceAtGenesis(t, source, "")
	history := filepath.Join(fixture, "history")
	s.handlers(ctx, true)
	if err := s.bootstrap(ctx, history, 5); err != nil {
		t.Fatal(err)
	}
	tail, err := jsonfile.Read[l1sync.BatchPublication](filepath.Join(fixture, "gloas.verified-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(fixture, "publication-evidence-gloas")
	batches, err := l1sync.VerifyPublications(ctx, s.image, route, evidence, tail.Accepted.H, tail.ID)
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := jsonfile.Read[struct{ Instance common.Hash }](route)
	if err != nil {
		t.Fatal(err)
	}
	var facts []protocol.FinalizedRange
	for _, b := range batches {
		checkpoint, err := jsonfile.Read[struct{ Checkpoint struct{ ID common.Hash } }](filepath.Join(fixture, "window", "accepted-"+b.ID.Hex()+".json"))
		if err != nil {
			t.Fatal(err)
		}
		facts = append(facts, protocol.FinalizedRange{Head: b.Accepted.Head, BatchID: b.Accepted.BatchID, ID: b.ID, RegisteredID: checkpoint.Checkpoint.ID, Outbox: &b.Accepted.Outbox})
	}
	if err := s.node.PublishSettlement(protocol.SettlementView{Network: s.image.ConsensusProfile().Instance, Genesis: s.image.Commitments.GenesisBlockID, Instance: deployment.Instance, Finalized: &tail.Accepted.Head, FinalizedID: tail.ID, FinalizedRecords: facts}); err != nil {
		t.Fatal(err)
	}
	pair := []da.RecoveryArchive{{FailureDomain: "a", Root: t.TempDir()}, {FailureDomain: "b", Root: t.TempDir()}}
	var withheld string
	var complete []byte
	for i, a := range pair {
		if err := os.CopyFS(filepath.Join(a.Root, "finality"), os.DirFS(evidence)); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(filepath.Join(a.Root, "history"), os.DirFS(history)); err != nil {
			t.Fatal(err)
		}
		for j, name := range []string{"fulu", "gloas"} {
			b := batches[j]
			data, err := os.ReadFile(filepath.Join(fixture, name+".blobs"))
			if err != nil {
				t.Fatal(err)
			}
			raw, err := b.Manifest.ABIEncode()
			if err != nil {
				t.Fatal(err)
			}
			manifest := filepath.Join(a.Root, dastore.ManifestKey(b.Manifest.NetworkInstanceID, b.Accepted.BatchID))
			if err := os.MkdirAll(filepath.Join(filepath.Dir(manifest), "blobs"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(manifest, raw, 0600); err != nil {
				t.Fatal(err)
			}
			const size = len(kzg4844.Blob{})
			if len(data) != size*len(b.BlobVersionedHashes) {
				t.Fatal("wrong fixture blob count")
			}
			for n := range b.BlobVersionedHashes {
				path := filepath.Join(a.Root, dastore.BlobKey(b.Manifest.NetworkInstanceID, b.Accepted.BatchID, n))
				value := data[n*size : (n+1)*size]
				if i == 1 && j == 0 && n == 0 {
					withheld, complete = path, value
					continue
				}
				if err := os.WriteFile(path, value, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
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
	if _, err := recoveryarchive.Verify(ctx, s.image, route, pair[0].Root, wrong); err == nil || !strings.Contains(err.Error(), "different Accepted endpoint") {
		t.Fatal("substituted finalized state root", err)
	}
	if changed, err := s.maintainSignatures(ctx, true); err != nil || !changed {
		t.Fatal("complete archives", changed, err)
	}
	p, err := s.node.SignatureProgress()
	if err != nil || p.Through != batches[0].Accepted.H || p.RemovedSidecars != p.Through {
		t.Fatal(p, err)
	}
	if s.signer.RetiredThrough() != p.Through {
		t.Fatal("signer retirement differs from eligible Batch")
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
	first := batches[0].Accepted.BatchID
	if err := recoveryarchive.ReleasePrepared(ctx, s.image, s.node, prepared, route, mounts, first, 1); err == nil {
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
		t.Fatal("second finalized Batch", changed, err)
	}
	p, err = s.node.SignatureProgress()
	if err != nil || p.Through != tail.Accepted.H || p.AcceptedID != tail.ID || p.RemovedSidecars != p.Through || s.signer.RetiredThrough() != p.Through {
		t.Fatal("incomplete multi-Batch retirement", p, err)
	}
	if _, err := s.node.Records().InstalledRecord(p.Through); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("last sidecar still available", err)
	}
	if err := recoveryarchive.ReleasePrepared(ctx, s.image, s.node, prepared, route, mounts, first, 1); err != nil {
		t.Fatal("release completed Submitter duty", err)
	}
	if _, err := prepared.PreparedInput(first, 1, da.SignatureInput); !errors.Is(err, da.ErrPreparedInputReleased) {
		t.Fatal("released Submitter signature still served", err)
	}
	if _, err := prepared.Blob(first, 0); err != nil {
		t.Fatal("release lost durable Blob", err)
	}
	for i, b := range batches {
		receipt, err := s.node.History().SignatureArchiveReceipt(b.Accepted.BatchID)
		if err != nil || receipt == nil || receipt.BatchID != b.Accepted.BatchID || receipt.AcceptedID != facts[i].ID || receipt.StartHeight != b.Manifest.StartHeight || receipt.EndHeight != b.Manifest.EndHeight || receipt.FailureDomains != [2]string{"a", "b"} {
			t.Fatal("lost independent coverage record", receipt, err)
		}
	}
	t.Logf("Through H%d, %d sidecars, %d logical bytes; last CL and signer compaction file deltas %+d and %+d bytes", p.Through, p.RemovedSidecars, p.ReleasedBytes, s.lastSignatureDiskDelta, s.lastSignerDiskDelta)

}
