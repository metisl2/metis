package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestOverlappingSignatureConflict(t *testing.T) {
	t.Parallel()
	src := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, src)
	native := installed(t, t.TempDir(), img)
	defer func() { _ = native.Close() }()
	if err := native.ReplayDirectory(t.Context(), src, 1, nil); err != nil {
		t.Fatal(err)
	}
	rawOriginal, err := native.Records().InstalledRecord(1)
	if err != nil {
		t.Fatal(err)
	}
	original, err := protocol.DecodeRecord(rawOriginal)
	if err != nil {
		t.Fatal(err)
	}
	artifact := func(production protocol.Record) (protocol.NativeReplay, protocol.SignaturePublicValues, protocol.ProofArtifact) {
		// Rebind the payload and winner before committing the alternative body.

		id, err := production.Open.AuctionID()
		if err != nil {
			t.Fatal(err)
		}
		production.Winner.Bid.AuctionID = id
		production.Winner.Bid.Payload = protocol.PayloadCommitment(protocol.Hash(id), production.Winner.Descriptor, nil)
		production.Selection.AuctionID = id
		production.Selection.WinningBid, err = production.Winner.Bid.BidID()
		if err != nil {
			t.Fatal(err)
		}

		production.Header.BodyRoot, err = production.BodyRoot()
		if err != nil {
			t.Fatal(err)
		}
		r, err := production.NativeReplay()
		if err != nil {
			t.Fatal(err)
		}
		m, err := da.SummarizeReplayRange(1, 1, func(uint64) (protocol.PublicReplay, error) { return r.Public(), nil }, img.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		j := protocol.SignaturePublicValues{NetworkInstanceID: m.NetworkInstanceID, ProtocolVersion: r.Public().Body().BuildContext().ProtocolVersion, SignatureProofVersion: 1, StartHeight: 1, EndHeight: 1, ParentBlockID: m.ParentBlockID, LastBlockID: m.LastBlockID, AuthListCommitment: m.AuthListCommitment}
		a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: common.Hash{1}, VerifyingKeyID: common.Hash{2}, FormatID: common.Hash{3}, PublicValues: j.Bytes(), Proof: []byte{1}}
		return r, j, a
	}
	for _, installedAs := range []string{"native", "proof"} {
		t.Run(installedAs, func(t *testing.T) {
			path := t.TempDir()
			n := installed(t, path, img)
			defer func() {
				if n != nil {
					_ = n.Close()
				}
			}()
			r, j, prior := artifact(*original)
			if installedAs == "proof" {
				err := n.InstallSignatureRange(t.Context(), testRangeVerifier{j}, &prior, func(h uint64) (EvidenceHeight, error) {
					b, err := native.ExportBundle(h)
					return EvidenceHeight{Record: r, Witness: b.Witness, Source: b.Source}, err
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := n.Records().InstalledRecord(1); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
					t.Fatal("proof installation retained native record", err)
				}
			} else if err := n.ReplayDirectory(t.Context(), src, 1, nil); err != nil {
				t.Fatal(err)
			}
			offer := func(candidate protocol.Record, valid bool) error {
				r, j, a := artifact(candidate)
				if !valid {
					a.Proof = []byte{2}
				}
				return n.CheckSignatureConflict(t.Context(), testRangeVerifier{j}, &a, []protocol.NativeReplay{r})
			}
			candidate := *original
			if err := offer(candidate, true); err != nil || n.Halted() {
				t.Fatal("identical history halted", err)
			}
			candidate.Header.Time++
			if err := offer(candidate, false); err == nil || n.Halted() {
				t.Fatal("invalid proof halted")
			}
			unrelated := candidate
			unrelated.Open.ValidatorKeyID[0] ^= 1
			if err := offer(unrelated, true); err != nil || n.Halted() {
				t.Fatal("different validator halted node", err)
			}
			if err := offer(candidate, true); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
				t.Fatal("authenticated conflicting result did not halt", err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n, err = OpenNode(path, img)
			if err != nil {
				t.Fatal(err)
			}
			if !n.Halted() {
				t.Fatal("lost durable halt")
			}
			raw, err := storage.ReadConflictEvidence(n.cl)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Artifact protocol.ProofArtifact
				Records  [][]byte
			}
			r, _, incoming := artifact(candidate)
			encoded, err := r.MarshalSSZ()
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &got); err != nil || !bytes.Equal(got.Artifact.PublicValues, incoming.PublicValues) || !bytes.Equal(got.Artifact.Proof, incoming.Proof) || len(got.Records) != 1 || !bytes.Equal(got.Records[0], encoded) {
				t.Fatal("lost incoming conflict evidence", err)
			}
			if installedAs == "proof" {
				saved, err := n.History().SignatureEvidence(1)
				if err != nil || saved == nil || !bytes.Equal(saved.PublicValues, prior.PublicValues) || !bytes.Equal(saved.Proof, prior.Proof) {
					t.Fatal("lost installed proof", err)
				}
			} else if _, err := n.Records().InstalledRecord(1); err != nil {
				t.Fatal("lost installed signed record", err)
			}
		})
	}
}
