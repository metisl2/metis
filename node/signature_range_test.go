package node

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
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

func TestSignatureRangeAtomicRecovery(t *testing.T) {
	src := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, src)
	native := installed(t, t.TempDir(), img)
	t.Cleanup(func() { _ = native.Close() })
	if err := native.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
		t.Fatal(err)
	}
	profile := common.HexToHash("0x55")
	j, err := da.InstalledSignatureJournal(t.Context(), 1, 3, profile, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain), img.ProfilesAt, native.Records())
	if err != nil {
		t.Fatal(err)
	}
	a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: profile, VerifyingKeyID: profile, FormatID: profile, PublicValues: j.Bytes(), Proof: []byte{1}}
	load := func(h uint64) (EvidenceHeight, error) {
		r, err := native.Records().InstalledReplay(h)
		if err != nil {
			return EvidenceHeight{}, err
		}
		b, err := native.ExportBundle(h)
		return EvidenceHeight{Record: r, Witness: b.Witness, Source: b.Source}, err
	}
	t.Run("checkpoint prefix", func(t *testing.T) {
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
		if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{j}, &a, read); err == nil || n.Head() != parent {
			t.Fatal("installed truncated prefix across checkpoint", err)
		}
		withhold = false
		heights = nil
		if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{j}, &a, read); err != nil || n.Head() != native.Head() || !slices.Equal(heights, []uint64{1, 2, 3}) {
			t.Fatal("failed to reconstruct complete checkpoint prefix", heights, err)
		}
	})
	t.Run("replace retained proof", func(t *testing.T) {
		path := t.TempDir()
		n := installed(t, path, img)
		defer func() {
			if n != nil {
				_ = n.Close()
			}
		}()
		if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{j}, &a, load); err != nil {
			t.Fatal(err)
		}
		oldID, err := a.ID()
		if err != nil {
			t.Fatal(err)
		}
		subJournal, err := da.InstalledSignatureJournal(t.Context(), 2, 3, profile, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain), img.ProfilesAt, native.Records())
		if err != nil {
			t.Fatal(err)
		}
		subProof := a
		subProof.PublicValues = subJournal.Bytes()
		if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{subJournal}, &subProof, nil); err != nil {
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
		if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{j}, &replacement, nil); err != nil {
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
		m, _, err := da.BuildBatch(signed, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain))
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
		final := protocol.FinalizedRange{ID: common.Hash{7}, RegisteredID: common.Hash{8}, BatchID: batch, Head: head, Outbox: &box}
		if err := n.PublishSettlement(protocol.SettlementView{Network: j.NetworkInstanceID, Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{9}, Finalized: &head, FinalizedID: final.ID, FinalizedRecords: []protocol.FinalizedRange{final}}); err != nil {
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
		for _, tc := range []struct {
			name            string
			native, corrupt bool
		}{
			{"missing", false, false}, {"corrupt", false, true}, {"native fallback", true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := t.TempDir()
				n := installed(t, path, img)
				if tc.native {
					if err := n.ReplayDirectory(t.Context(), src, 3, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{j}, &a, load); err != nil {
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
			bad := a
			bad.Proof = []byte{2}
			if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{j}, &bad, load); err == nil || n.Head() != parent {
				t.Fatal("invalid proof advanced history")
			}
			corrupt := func(h uint64) (EvidenceHeight, error) {
				v, err := load(h)
				if h == 3 {
					v.Witness = nil
				}
				return v, err
			}
			if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{j}, &a, corrupt); err == nil || n.Head() != parent {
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
				if err := n.InstallSignatureRange(t.Context(), profile, testRangeVerifier{j}, &a, load); err != nil {
					t.Fatal(err)
				}
			}()
			if stopped != (stage != "complete") {
				t.Fatal("missed interruption")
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
