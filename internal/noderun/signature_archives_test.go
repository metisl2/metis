package noderun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/snapshot"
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
	m, blobs, err := da.BuildBatch(prefix, img.Schedule)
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
		if err := recoveryarchive.RestoreSettlement(t.Context(), img, root, n, b); err != nil {
			return err
		}
		if n.Head() != head {
			t.Fatal("signed archive head")
		}
		inputs, keys, err := da.RecoverLocatedBatch(m, hashes, img.Schedule, func(i int) (da.MatchedBlob, error) {
			data, err := os.ReadFile(filepath.Join(root, dastore.BlobKey(m.NetworkInstanceID, id, i)))
			if err != nil {
				return da.MatchedBlob{}, err
			}
			return da.MatchBlob(data, hashes[i])
		})
		if err != nil {
			t.Fatal(err)
		}
		scratch := t.TempDir()
		if err := img.Install(scratch); err != nil {
			t.Fatal(err)
		}
		unsigned, err := node.OpenNode(scratch, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unsigned.Close() }()
		for id, k := range keys {
			if err := unsigned.RetainPublicKey(protocol.KeyRecord{Algorithm: k.Algorithm, KeyID: id}, k.PublicKey); err != nil {
				t.Fatal(err)
			}
		}
		for i := range inputs {
			if err := unsigned.ApplyAcceptedReplay(t.Context(), &inputs[i]); err != nil {
				t.Fatal(err)
			}
		}
		for _, restored := range []*node.Node{n, unsigned} {
			n := restored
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
				raw, err := n.Records().InstalledRecord(h)
				if n == unsigned {
					if !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
						t.Fatalf("unexpected raw signatures at H%d: %v", h, err)
					}
				} else if err != nil || !bytes.Equal(raw, prefix[h-1]) {
					t.Fatalf("mounted signed record differs at H%d: %v", h, err)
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
				if _, found := n.KeyRevealSidecar(w.Reveal); n == unsigned && found {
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
	// This synthetic settlement has no authenticated program. Require
	// each domain to supply its own signed material. Reproduce the prior
	// unsigned assertions on an isolated conditional replay below.
	for _, a := range pair {
		if err := recover(a.Root); err == nil || !strings.Contains(err.Error(), "SIGNATURE_AUTH_PENDING") {
			t.Fatal("missing native signature", err)
		}
		for i, data := range prefix {
			put(a.Root, fmt.Sprintf("history/%d.ssz", i+1), data)
		}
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
	if _, err := recoveryarchive.Verify(t.Context(), img, "missing-route", pair[0].Root, f, src.node); err == nil {
		t.Fatal("unauthenticated publication accepted")
	}
}

func archiveFinalizedRange(t *testing.T, fixture string, b publication.Settlement) protocol.FinalizedRange {
	t.Helper()
	checkpoint, err := jsonfile.Read[struct {
		Checkpoint struct {
			ID           common.Hash
			Registration struct{ HistoryVersion protocol.HistoryVersion }
		}
	}](filepath.Join(fixture, "window", "accepted-"+b.AcceptedID.Hex()+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return protocol.FinalizedRange{Head: b.Accepted.BlockAnchor, ProofConfigHash: b.Accepted.ProofConfigHash, BatchCommitment: b.Accepted.BatchCommitment, ID: b.AcceptedID, RegisteredID: checkpoint.Checkpoint.ID, HistoryVersion: checkpoint.Checkpoint.Registration.HistoryVersion, Outbox: &b.Accepted.Outbox}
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
	t.Run("finalized replay overlap", func(t *testing.T) {
		checkFinalizedOverlap(t, s, fixture, batches)
	})
	deployment, err := jsonfile.Read[struct{ Instance common.Hash }](route)
	if err != nil {
		t.Fatal(err)
	}
	var facts []protocol.FinalizedRange
	for _, b := range batches {
		facts = append(facts, archiveFinalizedRange(t, fixture, b))
	}
	connectFinalityFixture(t, s, fixture, route)
	view := protocol.SettlementFacts{Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID, Instance: deployment.Instance, Finalized: &tail.Accepted.BlockAnchor, FinalizedID: tail.AcceptedID, FinalizedRecords: facts}
	if err := s.node.PublishSettlement(view); err != nil {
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
		for j, name := range []string{"first", "next"} {
			b := batches[j].Batches[0]
			data, err := os.ReadFile(filepath.Join(fixture, name+".blobs"))
			if err != nil {
				t.Fatal(err)
			}
			raw, err := b.Manifest.ABIEncode()
			if err != nil {
				t.Fatal(err)
			}
			manifest := filepath.Join(a.Root, dastore.ManifestKey(b.Manifest.NetworkInstanceID, b.BatchID))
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
				path := filepath.Join(a.Root, dastore.BlobKey(b.Manifest.NetworkInstanceID, b.BatchID, n))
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
	d := archiveIntervals{
		root: fixture, source: source, history: history, route: route, evidence: evidence,
		s: s, pubs: batches, view: view,
	}
	t.Run("mounted endpoints", func(t *testing.T) { d.checkMounts(t, pair) })
	t.Run("sparse audit", d.checkSparseAudit)
	t.Run("rotated recovery approval", d.checkRotation)
	t.Run("offline signature proof", d.checkOfflineProof)
	t.Run("independent unsigned mounts", func(t *testing.T) {
		for _, a := range pair {
			t.Run(a.FailureDomain, func(t *testing.T) {
				// Only this restore gets an unsigned copy. Later custody
				// checks still use the original, independent mounts.
				mount := t.TempDir()
				if err := os.CopyFS(mount, os.DirFS(a.Root)); err != nil {
					t.Fatal(err)
				}
				signed, err := filepath.Glob(filepath.Join(mount, "history", "*.ssz"))
				if err != nil || uint64(len(signed)) != tail.Accepted.H {
					t.Fatalf("expected H1-H%d signed fixture, got %d files: %v", tail.Accepted.H, len(signed), err)
				}
				for _, path := range signed {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
				dir := t.TempDir()
				if err := s.image.Install(dir); err != nil {
					t.Fatal(err)
				}
				dst, err := node.OpenNode(dir, s.image)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = dst.Close() }()
				verified, err := publication.VerifyFinalized(ctx, s.image, route, filepath.Join(mount, "finality"), tail.Accepted.H, tail.AcceptedID, publication.ExactEndpoint)
				if err != nil {
					t.Fatal(err)
				}
				for _, interval := range verified {
					if !interval.AllowsUnsigned() {
						t.Fatal("fixture needs approved intervals")
					}
					if err := recoveryarchive.RestoreSettlement(ctx, s.image, mount, dst, interval); err != nil {
						t.Fatal(err)
					}
				}
				if dst.Head() != s.node.Head() {
					t.Fatal("mounted recovery differs from signed head")
				}
				for h := uint64(1); h <= dst.Head().H; h++ {
					if _, err := dst.Records().InstalledRecord(h); !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
						t.Fatalf("H%d unexpectedly signed: %v", h, err)
					}
				}
			})
		}
	})
	wrong := facts[0]
	wrong.Head.ExecutionRoot[0] ^= 1
	if _, err := recoveryarchive.Verify(ctx, s.image, route, pair[0].Root, wrong, s.node); err == nil || !strings.Contains(err.Error(), "different Accepted endpoint") {
		t.Fatal("substituted finalized state root", err)
	}
	wrong = facts[0]
	wrong.ProofConfigHash[0] ^= 1
	if _, err := recoveryarchive.Verify(ctx, s.image, route, pair[0].Root, wrong, s.node); err == nil || !strings.Contains(err.Error(), "different Accepted endpoint") || s.node.Halted() {
		t.Fatal("substituted historical program", err)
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
		t.Fatal("second finalized settlement range", changed, err)
	}
	p, err = s.node.SignatureProgress()
	if err != nil || p.Through != tail.Accepted.H || p.AcceptedID != tail.AcceptedID || p.RemovedSidecars != p.Through || s.signer.RetiredThrough() != p.Through {
		t.Fatal("incomplete retirement across settlement ranges", p, err)
	}
	if _, err := s.node.Records().InstalledRecord(p.Through); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("last sidecar still available", err)
	}
	checkCommittedSource(t, s, http.StatusGone)
	if err := recoveryarchive.ReleasePrepared(ctx, s.image, s.node, prepared, route, mounts, first, 1); err != nil {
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
	t.Run("unapproved Gateway fallback", func(t *testing.T) {
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		remote, client := serviceAtGenesis(t, source, ""), serviceAtGenesis(t, source, "")
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		check(remote.bootstrap(ctx, history, 5))
		remote.handlers(ctx, true)
		var requests atomic.Int64
		remote.host.Handle(p2p.History, func(id peer.ID, raw []byte) ([]byte, error) {
			requests.Add(1)
			return remote.history.Manifest(id, raw)
		})
		connectFinalityFixture(t, client, fixture, route)
		client.retention.FinalityEvidence = t.TempDir()
		for _, b := range batches {
			raw, err := b.Batches[0].Manifest.ABIEncode()
			check(err)
			check(os.WriteFile(filepath.Join(client.retention.FinalityEvidence, b.Accepted.BatchCommitment.Hex()+".manifest.abi"), raw, 0600))
		}
		check(client.node.PublishSettlement(protocol.SettlementFacts{Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID, Instance: deployment.Instance, Finalized: &tail.Accepted.BlockAnchor, FinalizedID: tail.AcceptedID, FinalizedRecords: facts}))
		addr := peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}
		check(client.host.Connect(ctx, addr))
		check(client.reconcile(ctx, addr, remote.node.Head(), nil, true))
		if client.node.Head() != remote.node.Head() || requests.Load() != 0 {
			t.Fatalf("signed fallback to H%d requested %d range witnesses", client.node.Head().H, requests.Load())
		}
		for h := uint64(1); h <= 5; h++ {
			_, err := client.node.Records().InstalledRecord(h)
			check(err)
		}
	})
	t.Run("peer after signature retirement", func(t *testing.T) {
		client := serviceAtGenesis(t, source, "")
		connectFinalityFixture(t, client, fixture, route)
		if err := client.node.PublishSettlement(protocol.SettlementFacts{Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID, Instance: deployment.Instance, Finalized: &tail.Accepted.BlockAnchor, FinalizedID: tail.AcceptedID, FinalizedRecords: facts}); err != nil {
			t.Fatal(err)
		}
		if err := client.host.Connect(ctx, peer.AddrInfo{ID: s.host.ID(), Addrs: s.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
		pin := os.Getenv("METIS_RECOVERY_APPROVAL")
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		if err := client.pullFinalized(ctx, s.host.ID()); !errors.Is(err, publication.ErrSignatureAuthPending) || !strings.Contains(err.Error(), "SIGNATURE_AUTH_PENDING") || client.node.Head().H != 0 || client.node.Halted() {
			t.Fatal("unapproved peer history", err)
		}
		t.Setenv("METIS_RECOVERY_APPROVAL", pin)
		for _, f := range facts {
			if err := client.pullFinalized(ctx, s.host.ID()); err != nil {
				t.Fatal(err)
			}
			head := client.node.Head()
			box, err := client.node.InstalledOutbox(head)
			if err != nil || head.BlockAnchor() != f.Head || box != *f.Outbox {
				t.Fatal("peer did not reach exact Accepted endpoint", err)
			}
			if _, err := client.node.Records().InstalledRecord(head.H); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
				t.Fatal("expected detached replay", err)
			}
		}
		want := s.node.Head()
		if client.node.Head() != want {
			t.Fatal("incomplete peer recovery")
		}
		if err := client.node.Close(); err != nil {
			t.Fatal(err)
		}
		// Cold start cannot rely on the remote peer or the settlement index.
		reopen := func() *node.Node {
			t.Helper()
			n, err := node.OpenNode(client.dataDir, client.image)
			if err != nil {
				t.Fatal(err)
			}
			if n.Head() != want || n.Halted() {
				t.Fatal("lost installed head")
			}
			return n
		}
		journal, err := testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = journal.Close() }()
		profile, err := jsonfile.Read[map[string]json.RawMessage](pin)
		if err != nil {
			t.Fatal(err)
		}
		profile["AllowSigning"] = json.RawMessage("false")
		data, err := json.Marshal(profile)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "observer.json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		// Warm the exact H5 journal fence, then change only local approval.
		// The original signer and its CL store stay open throughout.
		checkArchiveError(t, s.node.CheckSigningHistory(s.signer))
		t.Setenv("METIS_RECOVERY_APPROVAL", path)
		if err := s.node.CheckSigningHistory(s.signer); err == nil || s.node.Halted() || s.signer.RetiredThrough() != p.Through {
			t.Fatal("cached retirement retained signer authorization", err)
		}
		n := reopen()
		if err := n.CheckSigningHistory(journal); err == nil || n.Halted() || !strings.Contains(err.Error(), "signer approval") {
			t.Fatal("observer resumed signing", err)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		t.Setenv("METIS_RECOVERY_APPROVAL", pin)
		checkArchiveError(t, s.node.CheckSigningHistory(s.signer))
		n = reopen()
		t.Run("rotate across finalized suffix", func(t *testing.T) {
			first := facts[0]
			index, err := publication.ReadNativeOpening(filepath.Join(fixture, "accepted-finality"), first.ID, first.RegisteredID)
			if err != nil {
				t.Fatal(err)
			}
			dep, err := publication.ReadRoute(route, client.image)
			if err != nil {
				t.Fatal(err)
			}
			trust := snapshot.Trust{Route: dep.AcceptedRoute, RegisteredID: first.RegisteredID, AcceptedID: first.ID, HistoryVersion: first.HistoryVersion}
			job, err := n.History().PrepareStateRotation(ctx, trust, index.Registration, index.Target)
			if err != nil {
				t.Fatal(err)
			}
			if err := job.Close(); err != nil || n.Head() != want || n.Halted() {
				t.Fatal("preparation changed installed history", err)
			}
		})
		if err := n.CheckSigningHistory(journal); err != nil {
			t.Fatal(err)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		t.Setenv("METIS_RECOVERY_APPROVAL", "")
		if n, err = node.OpenNode(client.dataDir, client.image); err == nil {
			_ = n.Close()
			t.Fatal("reopened after revocation")
		}
		t.Setenv("METIS_RECOVERY_APPROVAL", pin)
		// Tamper only with the first certificate. A genuine later endpoint
		// and valid per-record hashes must not authorize that earlier range.
		db, err := pebble.New(filepath.Join(client.dataDir, "genesis", "cl"), 16, 16, "", false)
		if err != nil {
			t.Fatal(err)
		}
		certKey := append([]byte("installed-finality/"), facts[0].ID.Bytes()...)
		raw, err := db.Get(certKey)
		if err != nil {
			t.Fatal(err)
		}
		var cert map[string]json.RawMessage
		if err := json.Unmarshal(raw, &cert); err != nil {
			t.Fatal(err)
		}
		var opening publication.NativeOpening
		if err := json.Unmarshal(cert["Opening"], &opening); err != nil {
			t.Fatal(err)
		}
		opening.Index.Registry.Proxy.StorageProof = nil
		cert["Opening"], err = json.Marshal(opening)
		if err != nil {
			t.Fatal(err)
		}
		raw, err = json.Marshal(cert)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(db.Put(certKey, raw), db.Close()); err != nil {
			t.Fatal(err)
		}
		if n, err = node.OpenNode(client.dataDir, client.image); err == nil {
			_ = n.Close()
			t.Fatal("missing intermediate registry opening accepted")
		}
	})
	t.Run("earlier signer approval withdrawn", func(t *testing.T) {
		if err := s.node.Close(); err != nil {
			t.Fatal(err)
		}
		c := node.Coordinator{VerifyFinality: func(o *publication.NativeOpening, img *genesis.Image, instance common.Hash, f protocol.FinalizedRange, m da.BatchManifest) (bool, error) {
			signing, err := o.VerifyReplay(img, instance, f, m)
			return signing && f.ID != facts[0].ID, err
		}}
		n, err := c.Open(ctx, s.dataDir, s.image)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		if err := n.PublishSettlement(protocol.SettlementFacts{Network: s.image.NetworkInstanceID(), Genesis: s.image.Commitments.GenesisBlockID, Instance: deployment.Instance, Finalized: &tail.Accepted.BlockAnchor, FinalizedID: tail.AcceptedID, FinalizedRecords: facts}); err != nil {
			t.Fatal(err)
		}
		if err := n.CheckSigningHistory(s.signer); err == nil || !strings.Contains(err.Error(), "signer approval") || n.Halted() {
			t.Fatal("H5 retirement covered missing H2 authority", err)
		}
		t.Run("Prepared custody", func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			// A competing partition can intersect part of each interval.
			if err := n.CheckSignatureRelease(ctx, 2, 4, deployment.Instance); err == nil || !strings.Contains(err.Error(), "signer approval") {
				t.Fatal("later approval authorized an overlapping Batch", err)
			}
			check(n.CheckSignatureRelease(ctx, 3, 4, deployment.Instance))
			dir := filepath.Join(t.TempDir(), "prepared")
			check(os.CopyFS(dir, os.DirFS(filepath.Join(fixture, "archive"))))
			a, err := da.OpenArchive(dir, false)
			check(err)
			inputs := func() [2][]byte {
				var result [2][]byte
				for i := range result {
					raw, err := a.PreparedInput(first, uint64(i+1), da.SignatureInput)
					check(err)
					if len(raw) == 0 {
						t.Fatal("empty Prepared signature")
					}
					result[i] = bytes.Clone(raw)
				}
				return result
			}
			before := inputs()
			blob, err := a.Blob(first, 0)
			check(err)
			release := recoveryarchive.ReleasePrepared(ctx, s.image, n, a, route, mounts, first, 1)
			check(a.Close())
			a, err = da.OpenArchive(dir, false)
			check(err)
			defer func() { check(a.Close()) }()
			got, err := a.Blob(first, 0)
			check(err)
			if release == nil || !strings.Contains(release.Error(), "signer approval") || !reflect.DeepEqual(before, inputs()) || !reflect.DeepEqual(blob, got) {
				t.Fatal("withdrawn H2 approval must preserve both signatures and the Blob", release)
			}
			c.VerifyFinality = nil
			check(recoveryarchive.ReleasePrepared(ctx, s.image, n, a, route, mounts, first, 1))
			if _, err := a.PreparedInput(first, 1, da.SignatureInput); !errors.Is(err, da.ErrPreparedInputReleased) {
				t.Fatal("restoring approval failed to release the retained task", err)
			}
		})
	})
	t.Logf("Through H%d, %d sidecars, %d logical bytes; last CL and signer compaction file deltas %+d and %+d bytes", p.Through, p.RemovedSidecars, p.ReleasedBytes, s.lastSignatureDiskDelta, s.lastSignerDiskDelta)

}

func archiveBlobSource(t *testing.T, fixture, name string, p publication.Settlement) replay.BlobSources {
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
	if err := resume(publications[:1], archiveBlobSource(t, fixture, "first", publications[0])); err != nil {
		t.Fatal(err)
	}
	cursor := filepath.Join(dst, "genesis", "da-replay-checkpoint.json")
	before, err := os.ReadFile(cursor)
	if err != nil {
		t.Fatal(err)
	}

	// Extend that same parent with an independently signed local H3.
	n, err := node.OpenNode(dst, s.image)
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
	if err = errors.Join(err, v.Close(), seq.Close()); err != nil {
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
	err = resume(publications, archiveBlobSource(t, fixture, "next", publications[1]))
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
	for height, raw := range records[:2] {
		if err := src.node.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		m, blobs, err := da.BuildBatch([][]byte{raw}, img.Schedule)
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
		files := map[string][]byte{
			dastore.ManifestKey(m.NetworkInstanceID, id): encoded,
			fmt.Sprintf("history/%d.ssz", height+1):      raw,
		}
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
		err = recoveryarchive.RestoreSettlement(t.Context(), img, root, n, s)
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
		facts = append(facts, archiveFinalizedRange(t, fixture, *b))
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
		if err := os.CopyFS(filepath.Join(a.Root, "history"), os.DirFS(history)); err != nil {
			t.Fatal(err)
		}
	}
	connectFinalityFixture(t, s, fixture, route)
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

func connectFinalityFixture(t *testing.T, s *service, fixture, route string) {
	t.Helper()
	deployment, err := publication.ReadRoute(route, s.image)
	if err != nil {
		t.Fatal(err)
	}
	s.node.SetFinalitySource(func(f protocol.FinalizedRange) (*publication.NativeOpening, error) {
		index, err := publication.ReadNativeOpening(filepath.Join(fixture, "accepted-finality"), f.ID, f.RegisteredID)
		if err != nil {
			return nil, err
		}
		return &publication.NativeOpening{Route: deployment.Identity, Index: index}, nil
	})
}
