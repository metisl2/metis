package node

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

type testRangeVerifier struct {
	journal protocol.SignaturePublicValues
}

func (v testRangeVerifier) Verify(_ context.Context, j protocol.SignaturePublicValues, a *protocol.ProofArtifact) error {
	if j != v.journal || !bytes.Equal(a.Proof, []byte{1}) && !bytes.Equal(a.Proof, []byte{1, 1}) {
		return errors.New("rejected fixture proof")
	}
	return nil
}

func installedTestRange(t *testing.T, n *Node, start, end uint64) (testRangeVerifier, protocol.ProofArtifact, func(uint64) (EvidenceHeight, error)) {
	t.Helper()
	j, err := da.InstalledSignatureJournal(t.Context(), start, end, 1, n.image.Schedule, n.Records())
	if err != nil {
		t.Fatal(err)
	}
	route := common.Hash{1}
	proof := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: route, VerifyingKeyID: route, FormatID: route, PublicValues: j.Bytes(), Proof: []byte{1}}
	load := func(h uint64) (EvidenceHeight, error) {
		r, err := n.Records().InstalledReplay(h)
		if err != nil {
			return EvidenceHeight{}, err
		}
		b, err := n.ExportBundle(h)
		return EvidenceHeight{Record: r, Witness: b.Witness, Source: b.Source}, err
	}
	return testRangeVerifier{j}, proof, load
}

func TestScheduledRevealRecovery(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	activation := start + 100
	schedule := func(enrollment protocol.SignaturePolicy) protocol.Schedule {
		t.Helper()
		rules := protocol.V1Rules()
		rules.Enrollment = enrollment
		plan, err := protocol.NewSchedule(1, start, []protocol.ProtocolUpgrade{{Timestamp: activation, Version: 2}},
			protocol.RuleTransition{From: 1, To: 2, Rules: rules})
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	img.Schedule = schedule(protocol.V1Rules().Enrollment)
	f := newRequestNodes(t, img)
	// Both requests enter under V1. Their V2 PoPs open the same public key.
	// The duplicate loses at business settlement, after enrollment validation.
	f.normal(append(f.creationTransactions(1, 1000), f.createSequencer(41, 10, 1000)...)...)
	parent := f.n.Head()
	key, err := crypto.ToECDSA(common.Hash{31: 10}.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	f.clock = testClock(activation)
	f.withReveals([]revealFixture{f.reveal(1, key), f.reveal(2, key)})
	if requestAt(t, f.n.native, 1).Status != state.Accepted || requestAt(t, f.n.native, 2).Status != state.Rejected {
		t.Fatal("expected one accepted and one rejected creation")
	}
	raw := f.steps[1].Record
	m, blobs, err := da.BuildBatch([][]byte{raw}, img.Schedule, img.GenesisAnchorRoot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	prepared, err := a.Collect(t.Context(), parent, da.SettlementTarget{}, img.Schedule,
		da.CollectionPolicy{Opening: f.n.History().PublishedOpening, Anchor: f.n.History().PublicationAnchor, Through: parent.H + 1, MaxWait: time.Minute},
		func(_ context.Context, h uint64) ([]byte, error) { return f.n.Records().InstalledRecord(h) })
	if err != nil || prepared.Manifest != m {
		t.Fatal("collector and batch builder disagree", err)
	}
	records, keys, err := da.RecoverBatchWithKeys(m, blobs, nil, img.Schedule, img.GenesisAnchorRoot())
	if err != nil || len(records) != 1 || records[0].BuildContext().ProtocolVersion != 2 || len(keys) != 1 {
		t.Fatal("wrong V2 dictionary", err)
	}
	input := EvidenceHeight{Record: records[0].ReplayRecord, Keys: keys}
	if err := f.replica.checkRangeKeys(&EvidenceHeight{Record: records[0].ReplayRecord}, nil); err != nil {
		t.Fatal(err)
	}

	// Keep the same signing rules, activation and version, but retire new bindings.
	retired := *img
	retired.Schedule = schedule(protocol.NoNewBindings())
	if _, _, err := da.BuildBatch([][]byte{raw}, retired.Schedule, img.GenesisAnchorRoot(), nil); err == nil {
		t.Fatal("built a batch with a retired enrollment algorithm")
	}
	if _, _, err := da.RecoverBatchWithKeys(m, blobs, nil, retired.Schedule, img.GenesisAnchorRoot()); err == nil {
		t.Fatal("recovered a batch with a retired enrollment algorithm")
	}
	dst := installed(t, t.TempDir(), &retired)
	defer func() { _ = dst.Close() }()
	for _, source := range []string{"peer", "range", "store"} {
		t.Run(source, func(t *testing.T) {
			staged := make(map[protocol.Hash]protocol.SigningKey)
			if source == "range" {
				staged = keys
			}
			if source == "store" {
				for id, k := range keys {
					if err := dst.RetainPublicKey(protocol.KeyRecord{KeyID: id, Algorithm: k.Algorithm}, k.PublicKey); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := dst.checkRangeKeys(&input, staged); !errors.Is(err, protocol.ErrUnsupportedSignatureAlgorithm) {
				t.Fatal("accepted retired reveal or misclassified it as missing", err)
			}
		})
	}
}

func TestSignatureRangeAtomicRecovery(t *testing.T) {
	t.Parallel()
	src := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, src)
	native := installed(t, t.TempDir(), img)
	t.Cleanup(func() { _ = native.Close() })
	if err := native.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
		t.Fatal(err)
	}
	routeID := common.HexToHash("0x55")
	j, err := da.InstalledSignatureJournal(t.Context(), 1, 3, 1, img.Schedule, native.Records())
	if err != nil {
		t.Fatal(err)
	}
	a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: routeID, VerifyingKeyID: routeID, FormatID: routeID, PublicValues: j.Bytes(), Proof: []byte{1}}
	load := func(h uint64) (EvidenceHeight, error) {
		r, err := native.Records().InstalledReplay(h)
		if err != nil {
			return EvidenceHeight{}, err
		}
		b, err := native.ExportBundle(h)
		return EvidenceHeight{Record: r, Witness: b.Witness, Source: b.Source}, err
	}
	t.Run("check every active binding", func(t *testing.T) {
		t.Parallel()
		n := installed(t, t.TempDir(), img)
		defer func() { _ = n.Close() }()
		if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &a, load); err != nil {
			t.Fatal(err)
		}
		r, digest, err := storage.LoadReplay(n.cl, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.cl.Put(storage.AuthenticatedReplayKey(1), digest[:]); err != nil {
			t.Fatal(err)
		}
		if got, err := n.authenticatedReplay(1, true); err != nil || !got.EqualInputs(r) {
			t.Fatal("coexisting valid references", err)
		}
		if err := n.cl.Put(storage.FinalizedReplayKey(1), digest[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := n.replayedNode(t.Context(), 1); err == nil || n.Halted() {
			t.Fatal("offline reference concealed damaged finalized dependency", err)
		}
		if err := n.cl.Delete(storage.FinalizedReplayKey(1)); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"network", "parent", "obligations"} {
			other := j
			switch field {
			case "network":
				other.NetworkInstanceID[0] ^= 1
			case "parent":
				other.ParentBlockID[0] ^= 1
			case "obligations":
				other.AuthListCommitment[0] ^= 1
			}
			artifact := a
			artifact.PublicValues = other.Bytes()
			id, err := artifact.ID()
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := protocol.MarshalSSZ(&artifact)
			if err != nil {
				t.Fatal(err)
			}
			if err := n.cl.Put(signatureArtifactKey(id), encoded); err != nil {
				t.Fatal(err)
			}
			if err := n.cl.Put(storage.SignatureReplayKey(1), append(id.Bytes(), digest[:]...)); err != nil {
				t.Fatal(err)
			}
			if _, err := n.signingReplay(1); err == nil || n.Halted() {
				t.Fatalf("accepted wrong %s in retained proof: %v", field, err)
			}
		}
	})
	t.Run("checkpoint prefix", func(t *testing.T) {
		t.Parallel()
		n := installed(t, t.TempDir(), img)
		defer func() { _ = n.Close() }()
		if err := n.ReplayDirectory(t.Context(), src, 2, nil); err != nil {
			t.Fatal(err)
		}
		// Exercise the online boundary after checkpoint authentication: the
		// checkpoint retains state but has no local ReplayRecords through H2.
		parent := n.Head()
		n.historyBase = &installedBase{Head: parent}
		heights := make([]uint64, 0, 3)
		var withhold bool
		read := func(h uint64) (EvidenceHeight, error) {
			heights = append(heights, h)
			input, err := load(h)
			if h == 2 && withhold {
				input.Witness = nil
			}
			return input, err
		}
		withhold = true
		if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &a, read); err == nil || n.Head() != parent {
			t.Fatal("installed truncated prefix across checkpoint", err)
		}
		withhold = false
		heights = nil
		if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &a, read); err != nil || n.Head() != native.Head() || !slices.Equal(heights, []uint64{1, 2, 3}) {
			t.Fatal("failed to reconstruct complete checkpoint prefix", heights, err)
		}
	})
	t.Run("replace retained proof", func(t *testing.T) {
		t.Parallel()
		path := t.TempDir()
		n := installed(t, path, img)
		defer func() {
			if n != nil {
				_ = n.Close()
			}
		}()
		if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &a, load); err != nil {
			t.Fatal(err)
		}
		oldID, err := a.ID()
		if err != nil {
			t.Fatal(err)
		}
		subJournal, err := da.InstalledSignatureJournal(t.Context(), 2, 3, 1, img.Schedule, native.Records())
		if err != nil {
			t.Fatal(err)
		}
		subProof := a
		subProof.PublicValues = subJournal.Bytes()
		if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{subJournal}, &subProof, nil); err != nil {
			t.Fatal(err)
		}
		subID, err := subProof.ID()
		if err != nil {
			t.Fatal(err)
		}
		for h, want := range []common.Hash{oldID, subID, subID} {
			ref, err := n.cl.Get(storage.SignatureReplayKey(uint64(h + 1)))
			if err != nil || len(ref) != 2*common.HashLength || common.BytesToHash(ref[:common.HashLength]) != want {
				t.Fatalf("partial replacement lost H%d reference: %v", h+1, err)
			}
		}
		replacement := a
		replacement.Proof = []byte{1, 1}
		if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &replacement, nil); err != nil {
			t.Fatal(err)
		}
		for _, old := range []common.Hash{oldID, subID} {
			if ok, err := n.cl.Has(signatureArtifactKey(old)); err != nil || !ok {
				t.Fatal("replacement prematurely deleted old artifact", err)
			}
			if err := n.cl.Delete(signatureArtifactKey(old)); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(n.cl.SyncKeyValue(), n.Close()); err != nil {
			t.Fatal(err)
		}
		n, err = OpenNode(path, img)
		if err != nil || n.Head() != native.Head() {
			t.Fatal("restart still depended on superseded proof", err)
		}
		for h := uint64(1); h <= 3; h++ {
			p, err := n.History().SignatureEvidence(h)
			if err != nil || p == nil || !bytes.Equal(p.Proof, replacement.Proof) {
				t.Fatalf("replacement unavailable at H%d: %v", h, err)
			}
		}
		var signed [][]byte
		for h := uint64(1); h <= 3; h++ {
			raw, err := native.Records().InstalledRecord(h)
			if err != nil {
				t.Fatal(err)
			}
			signed = append(signed, raw)
		}
		m, _, err := da.BuildBatch(signed, img.Schedule, img.GenesisAnchorRoot(), native.SourceInput)
		if err != nil {
			t.Fatal(err)
		}
		// The Accepted record carries the commitment to the settled Batches, not a Batch's ID.
		batch, err := da.SettledManifests{m}.ID()
		if err != nil {
			t.Fatal(err)
		}
		head := native.Head()
		box, err := native.InstalledOutbox(head)
		if err != nil {
			t.Fatal(err)
		}
		final := protocol.FinalizedRange{ID: common.Hash{7}, RegisteredID: common.Hash{8}, BatchCommitment: batch, Head: head.BlockAnchor(), Outbox: &box}
		if err := n.PublishSettlement(protocol.SettlementFacts{Network: j.NetworkInstanceID, Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{9}, Finalized: new(head.BlockAnchor()), FinalizedID: final.ID, FinalizedRecords: []protocol.FinalizedRange{final}}); err != nil {
			t.Fatal(err)
		}
		if err := n.InstallFinalizedRange(t.Context(), da.SettledManifests{m}, nil); err != nil {
			t.Fatal(err)
		}
		replaced, err := replacement.ID()
		if err != nil {
			t.Fatal(err)
		}
		if err := n.cl.Delete(signatureArtifactKey(replaced)); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(n.cl.SyncKeyValue(), n.Close()); err != nil {
			t.Fatal(err)
		}
		n, err = OpenNode(path, img)
		if err != nil || n.Head() != native.Head() {
			t.Fatal("finalized replacement did not survive loss of standalone proof", err)
		}
		sigRange, finalRange, err := n.History().EvidenceCoverage(3)
		if err != nil || sigRange.ID != (common.Hash{}) || finalRange.ID != batch {
			t.Fatal("advertised unavailable proof after finalized replacement", err)
		}
		progress, err := n.SignatureProgress()
		if err != nil || progress.Through != 0 {
			t.Fatal("switching retained evidence changed GC progress", err)
		}
	})
	t.Run("retained dependency at startup", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name            string
			native, corrupt bool
		}{
			{"missing", false, false}, {"corrupt", false, true}, {"native fallback", true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				path := t.TempDir()
				n := installed(t, path, img)
				if tc.native {
					if err := n.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &a, load); err != nil {
					t.Fatal(err)
				}
				if err := n.Close(); err != nil {
					t.Fatal(err)
				}
				db, err := pebble.New(filepath.Join(path, "genesis", "cl"), 16, 16, "", false)
				if err != nil {
					t.Fatal(err)
				}
				id, err := a.ID()
				if err != nil {
					t.Fatal(err)
				}
				key := signatureArtifactKey(id)
				if tc.corrupt {
					changed := a
					changed.Proof = []byte{2}
					raw, err := protocol.MarshalSSZ(&changed)
					if err != nil {
						t.Fatal(err)
					}
					err = db.Put(key, raw)
					if err != nil {
						t.Fatal(err)
					}
				} else if err := db.Delete(key); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(db.SyncKeyValue(), db.Close()); err != nil {
					t.Fatal(err)
				}
				n, err = OpenNode(path, img)
				if n != nil {
					defer func() { _ = n.Close() }()
				}
				if tc.native {
					if err != nil || n.Head() != native.Head() {
						t.Fatal("supplementary proof prevented native restart", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "restore height 1") {
					t.Fatal("startup did not reject broken proof at first dependent height", err)
				}
			})
		}
	})
	for _, stage := range []string{"signature-intent", "signature-height", "execution", "complete"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			var err error
			path := t.TempDir()
			n := installed(t, path, img)
			if stage != "execution" {
				if err := n.ReplayDirectory(t.Context(), src, 1, nil); err != nil {
					t.Fatal(err)
				}
			}
			parent := n.Head()
			var advances int
			n.OnExecutionHead = func(previous, current uint64) {
				advances++
				if previous != parent.E || current != native.Head().E || n.History().Head() != native.Head() {
					t.Fatalf("notified (%d, %d] before complete publication", previous, current)
				}
			}
			bad := a
			bad.Proof = []byte{2}
			if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &bad, load); err == nil || n.Head() != parent {
				t.Fatal("invalid proof advanced history")
			}
			corrupt := func(h uint64) (EvidenceHeight, error) {
				v, err := load(h)
				if h == 3 {
					v.Witness = nil
				}
				return v, err
			}
			if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &a, corrupt); err == nil || n.Head() != parent {
				t.Fatal("incomplete suffix advanced history")
			}
			stopped := false
			n.afterSync = func(point string) {
				if n.History().Head() != parent {
					t.Fatal("published intermediate head")
				}
				if point == stage {
					panic(stage)
				}
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						if r != stage {
							panic(r)
						}
						stopped = true
					}
				}()
				if err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &a, load); err != nil {
					t.Fatal(err)
				}
			}()
			if stopped != (stage != "complete") {
				t.Fatal("missed interruption")
			}
			// In the source archive H2 and H3 both inherit E1. Finishing
			// that suffix changes only H, while a stopped install exposes nothing.
			want := 0
			if !stopped && native.Head().E > parent.E {
				want = 1
			}
			if advances != want {
				t.Fatalf("%d notifications at %s for E%d to E%d, want %d", advances, stage, parent.E, native.Head().E, want)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n, err = OpenNode(path, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			if n.Head() != native.Head() {
				t.Fatal("recovered head differs")
			}
			for h := uint64(1); h <= 3; h++ {
				proof, err := n.History().SignatureEvidence(h)
				if err != nil || proof == nil {
					t.Fatalf("missing H%d proof: %v", h, err)
				}
				_, err = n.Records().InstalledRecord(h)
				if (h <= parent.H && err != nil) || (h > parent.H && !errors.Is(err, storage.ErrSignedRecordUnavailable)) {
					t.Fatalf("wrong raw availability at H%d: %v", h, err)
				}
			}
			v, err := n.History().SettlementView()
			if err != nil || v.Finalized != nil || v.Safe != nil {
				t.Fatalf("proof changed finality: %+v %v", v, err)
			}
		})
	}
}
