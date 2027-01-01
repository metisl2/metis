package node

import (
	"bytes"
	"context"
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

type conflictVerifier struct {
	testRangeVerifier
	coordinator *Coordinator
}

func (v conflictVerifier) Verify(ctx context.Context, j protocol.SignaturePublicValues, a *protocol.ProofArtifact) error {
	if !v.coordinator.TryLock() {
		return errors.New("conflict verifier ran under the coordinator")
	}
	v.coordinator.Unlock()
	return v.testRangeVerifier.Verify(ctx, j, a)
}

func TestOverlappingSignatureConflict(t *testing.T) {
	t.Parallel()
	src := archivedSourceDirectory(t)
	img := testgenesis.ApprovedFrom(t, src)
	native := installed(t, t.TempDir(), img)
	defer func() { _ = native.Close() }()
	if err := native.ReplayDirectory(t.Context(), src, 1, nil); err != nil {
		t.Fatal(err)
	}
	original, err := native.Records().InstalledReplay(1)
	if err != nil {
		t.Fatal(err)
	}
	artifact := func(r protocol.ReplayRecord) (protocol.ReplayRecord, protocol.SignaturePublicValues, protocol.ProofArtifact) {
		// Rebind the payload and winner before committing the alternative body.
		production, _ := r.Auction()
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

		r.ResultBody, err = production.Body()
		if err != nil {
			t.Fatal(err)
		}
		r.Header.BodyRoot, err = r.BodyRoot()
		if err != nil {
			t.Fatal(err)
		}
		m, err := da.SummarizeReplayRange(1, 1, func(uint64) (protocol.ReplayRecord, error) { return r, nil }, img.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		j := protocol.SignaturePublicValues{NetworkInstanceID: m.NetworkInstanceID, ProtocolVersion: r.BuildContext().ProtocolVersion, SignatureProofVersion: 1, StartHeight: 1, EndHeight: 1, ParentBlockID: m.ParentBlockID, LastBlockID: m.LastBlockID, AuthListCommitment: m.AuthListCommitment}
		a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: common.Hash{1}, VerifyingKeyID: common.Hash{2}, FormatID: common.Hash{3}, PublicValues: j.Bytes(), Proof: []byte{1}}
		return r, j, a
	}
	for _, installedAs := range []string{"native", "proof", "observer"} {
		t.Run(installedAs, func(t *testing.T) {
			path := t.TempDir()
			n := installed(t, path, img)
			defer func() {
				if n != nil {
					_ = n.Close()
				}
			}()
			r, j, prior := artifact(original)
			if installedAs == "observer" {
				raw, err := native.Records().InstalledRecord(1)
				if err != nil {
					t.Fatal(err)
				}
				m, _, err := da.BuildBatch([][]byte{raw}, img.Schedule)
				if err != nil {
					t.Fatal(err)
				}
				ms := da.SettledManifests{m}
				id, err := ms.ID()
				if err != nil {
					t.Fatal(err)
				}
				box, err := native.InstalledOutbox(native.Head())
				if err != nil {
					t.Fatal(err)
				}
				f := protocol.FinalizedRange{Head: native.Head().BlockAnchor(), ID: common.Hash{1}, RegisteredID: common.Hash{2}, BatchCommitment: id, Outbox: &box}
				n.coordinator.VerifyFinality = fixtureObserver
				if err := n.PublishSettlement(protocol.SettlementFacts{Network: img.NetworkInstanceID(), Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: &f.Head, FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
					t.Fatal(err)
				}
				_, _, load := installedTestRange(t, native, 1, 1)
				if err := n.InstallFinalizedRange(t.Context(), ms, load, false); err != nil {
					t.Fatal(err)
				}
				if _, err := n.signingReplay(1); err == nil {
					t.Fatal("observer reconciled a signer")
				}
			} else if installedAs == "proof" {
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
			offer := func(r protocol.ReplayRecord, valid bool) error {
				r, j, a := artifact(r)
				if !valid {
					a.Proof = []byte{2}
				}
				verifier := conflictVerifier{testRangeVerifier{j}, n.coordinator}
				commit, err := n.PrepareSignatureConflict(t.Context(), verifier, &a, []protocol.ReplayRecord{r})
				if err != nil {
					return err
				}
				n.coordinator.Lock()
				defer n.coordinator.Unlock()
				retry, err := commit()
				if retry {
					t.Fatal("unexpected generation change")
				}
				return err
			}
			if err := offer(r, true); err != nil || n.Halted() {
				t.Fatal("identical history halted", err)
			}
			r.Header.Time++
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			replay, journal, candidate := artifact(r)
			if _, err := n.PrepareSignatureConflict(ctx, testRangeVerifier{journal}, &candidate, []protocol.ReplayRecord{replay}); !errors.Is(err, context.Canceled) || n.Halted() {
				t.Fatal("cancelled verification did not stop cleanly", err)
			}
			if err := offer(r, false); err == nil || n.Halted() {
				t.Fatal("invalid proof halted")
			}
			unrelated := r
			edited, _ := unrelated.Auction()
			edited.Open.ValidatorKeyID[0] ^= 1
			body, editErr := edited.Body()
			if editErr != nil {
				t.Fatal(editErr)
			}
			unrelated.ResultBody = body
			if err := offer(unrelated, true); err != nil || n.Halted() {
				t.Fatal("different validator halted node", err)
			}
			confirm, err := n.PrepareSignatureConflict(t.Context(), testRangeVerifier{journal}, &candidate, []protocol.ReplayRecord{replay})
			if err != nil {
				t.Fatal(err)
			}
			n.coordinator.Lock()
			n.authentication.invalidate()
			retry, err := confirm()
			n.coordinator.Unlock()
			if !retry || err != nil || n.Halted() {
				t.Fatal("stale generation persisted a halt or skipped revalidation", retry, err)
			}
			if err := offer(r, true); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
				t.Fatal("authenticated conflicting result did not halt", err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n, err = (&Coordinator{VerifyFinality: fixtureObserver}).Open(t.Context(), path, img)
			if err != nil {
				t.Fatal(err)
			}
			if !n.Halted() || n.Head() != native.Head() {
				t.Fatal("lost durable halt or changed the installed head")
			}
			raw, err := storage.ReadConflictEvidence(n.cl)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Artifact protocol.ProofArtifact
				Records  [][]byte
			}
			r, _, incoming := artifact(r)
			encoded, err := protocol.MarshalSSZ(&r)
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
			} else if installedAs == "observer" {
				if n.Head() != native.Head() {
					t.Fatal("lost installed observer head")
				}
			} else if _, err := n.Records().InstalledRecord(1); err != nil {
				t.Fatal("lost installed signed record", err)
			}
		})
	}
}

// A Validator signs the result independently of the Sequencer's Bid.
// The latter's missing opening must not suppress a confirmed double vote.
func TestRetainedValidatorHeader(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	f.normal()
	n := f.n
	head := n.Head()
	n.base = &installedBase{Head: head}
	f.removePublicKey(n.native.Members[0].Key)
	if _, err := n.Records().InstalledRecord(1); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("expected unavailable bid opening", err)
	}
	prior, err := n.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	prior.Header.BodyRoot[0] ^= 1
	if err := n.CheckInstalledHeader(prior); err == nil || n.Halted() {
		t.Fatal("unauthenticated conflict", err)
	}
	prior.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &prior.Header)
	if err := n.CheckInstalledHeader(prior); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != head {
		t.Fatal("missing bid suppressed Validator conflict", err)
	}
	if ok, err := storage.HasConflictEvidence(n.cl); !ok || err != nil {
		t.Fatal("missing durable evidence", err)
	}
}
