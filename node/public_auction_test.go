package node

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	chainsnapshot "github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

func auctionTestSignature[T any](t *testing.T, signer *rolesigner.Signer, p protocol.SigningPurpose, value *T) protocol.NativeSignature {
	t.Helper()
	d, err := protocol.SigningDigest(p, value)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := testkeys.Sign(d[:], fixtureFor(signer).key)
	if err != nil {
		t.Fatal(err)
	}
	return protocol.NativeSignature(sig)
}

func TestProductionHooksExpireAfterAttempt(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	parent := f.n.Head()
	blocked := errors.New("gateway not ready")
	var checks, announcements int
	p := Production{
		BeforeOpen:      func() error { checks++; return blocked },
		OnRecovery:      func(protocol.SigningPurpose) { t.Fatal("reported recovery on fresh Open") },
		OnPublicAuction: func(protocol.PublicAuction) { announcements++ },
	}
	if raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, p); !errors.Is(err, blocked) || raw != nil {
		t.Fatal("fresh Open ignored the gate", err)
	}
	duty, err := f.val.AuctionDuty(parent.H+1, protocol.FirstAttempt)
	if err != nil || duty.Open != nil || f.n.Head() != parent {
		t.Fatal("blocked round reserved an Open", err)
	}
	f.block(consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1}})
	if checks != 1 || announcements != 0 || f.n.Head().H != parent.H+1 {
		t.Fatal("callbacks escaped the blocked attempt", checks, announcements)
	}
}

func TestPublicAuctionConflict(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	source := installed(t, t.TempDir(), img)
	defer func() { _ = source.Close() }()
	sequencerDir := t.TempDir()
	v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, sequencerDir, 2)
	defer func() { _ = v.Close(); _ = s.Close() }()
	var open, selected protocol.PublicAuction
	publish := func(a protocol.PublicAuction) {
		if a.Winner == nil {
			open = a
		} else {
			selected = a
		}
	}
	clock := testClock(source.Head().Time + 1)
	raw, err := source.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 1}}}, OnPublicAuction: publish})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("new signer journal cannot replace an uninstalled Selection", func(t *testing.T) {
		fresh := validatorSigner(t, t.TempDir(), 1)
		defer func() { _ = fresh.Close() }()
		parent := source.Head()
		if raw, err := source.Produce(t.Context(), &clock, fresh, s, protocol.Quote{BidGwei: 1}); raw != nil || err == nil || source.Head() != parent || source.Halted() {
			t.Fatal("expected reconciliation before opening a new round", err)
		}
		if body, _, err := fresh.Intent(parent.H+1, protocol.OpenSigning, 1); err != nil || body != nil {
			t.Fatal("new signer reserved the existing duty", err)
		}
	})
	newOpen := func(attempt uint64) protocol.PublicAuction {
		a := open
		var err error
		a.Open, err = source.open(open.Open.OpenTime+1, attempt)
		if err != nil {
			t.Fatal(err)
		}
		a.OpenSignature = auctionTestSignature(t, v, protocol.OpenSigning, &a.Open)
		return a
	}
	next := newOpen(open.Open.Attempt + 1)
	otherSel := selected
	otherSel.Selection.SignedTime++
	otherSel.Selection.RevealDeadline++
	otherSel.SelectionSignature = auctionTestSignature(t, v, protocol.SelectionSigning, &otherSel.Selection)
	newAttempt := next
	winner := r.Winner
	winner.Bid.AuctionID, err = next.Open.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	winner.Bid.Payload = protocol.PayloadCommitment(protocol.Hash(winner.Bid.AuctionID), winner.Descriptor, nil)
	winner.Signature = auctionTestSignature(t, s, protocol.BidSigning, &winner.Bid)
	newAttempt.Winner = &winner
	newAttempt.Selection, err = source.round().Selection(&protocol.Record{Open: next.Open, Winner: winner}, next.Open.BidDeadline)
	if err != nil {
		t.Fatal(err)
	}
	newAttempt.SelectionSignature = auctionTestSignature(t, v, protocol.SelectionSigning, &newAttempt.Selection)
	withNotice := func(a protocol.PublicAuction, round, at uint64) protocol.PublicAuction {
		n, err := protocol.NewRecoveryNotice(a.Open, a.Selection, round, at)
		if err != nil {
			t.Fatal(err)
		}
		sig := auctionTestSignature(t, v, protocol.NoticeSigning, &n)
		a.Recovery = protocol.DeliveryRecovery{RecoveryRound: round, Notice: &protocol.SignedRecoveryNotice{Notice: n, OriginalHeightValidatorSignature: sig[:]}}
		return a
	}
	notice := func(round, at uint64) protocol.PublicAuction { return withNotice(selected, round, at) }
	later := selected.Selection.RevealDeadline + 1
	first := notice(1, later)
	forged := newOpen(open.Open.Attempt)
	forged.OpenSignature = open.OpenSignature
	if err := source.ObservePublicAuction(&open, &forged); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("unauthenticated Open caused conflict or passed verification", err)
	}
	observer := installed(t, t.TempDir(), img)
	defer func() { _ = observer.Close() }()
	// A retry Open and a Selection of the earlier attempt belong to
	// separate compatible histories.
	retry := installed(t, t.TempDir(), img)
	defer func() { _ = retry.Close() }()
	if err := retry.ObservePublicAuction(&open, &next); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]protocol.PublicAuction{{open, selected}, {selected, selected}, {selected, first}, {first, notice(2, later+10)}} {
		if err := observer.ObservePublicAuction(&pair[0], &pair[1]); err != nil {
			t.Fatal("compatible signed observations", err)
		}
	}
	for _, stale := range [][2]protocol.PublicAuction{{next, open}, {notice(2, later+10), first}} {
		if err := observer.ObservePublicAuction(&stale[0], &stale[1]); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
			t.Fatal("stale signed auction accepted or halted", err)
		}
	}
	t.Run("out-of-order window neighbors", func(t *testing.T) {
		n := installed(t, t.TempDir(), img)
		defer func() { _ = n.Close() }()
		fourth, third := notice(4, later+30), notice(3, later+20)
		if err := n.ObservePublicAuction(nil, &first); err != nil {
			t.Fatal(err)
		}
		if err := n.ObservePublicAuction(&first, &fourth); err != nil {
			t.Fatal(err)
		}
		if err := n.ObservePublicAuction(&fourth, &third); !errors.Is(err, consensus.ErrSupersededDelivery) || n.Halted() {
			t.Fatal("consistent old authorization should stay superseded", err)
		}
		overlap := notice(2, later+1)
		if err := n.ObservePublicAuction(&fourth, &overlap); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
			t.Fatal("later Notice hid a conflicting older window", err)
		}
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = sequencerSigner(t, sequencerDir, 2)
	var restored bool
	if err := s.CheckResultAuthorization(r, false, func(saved *protocol.DeliveryAuthorization) error {
		restored = saved.Open.Open == selected.Open && bytes.Equal(saved.Open.Signature, selected.OpenSignature) &&
			saved.Selected.Selection == selected.Selection && bytes.Equal(saved.Selected.Signature, selected.SelectionSignature)
		return nil
	}, func([]byte) error { return consensus.ErrSafetyHalt }); err != nil || !restored {
		t.Fatalf("winner's original signed Open and Selection after restart: %v", err)
	}
	t.Run("direct Selection fences a retry Open across restart", func(t *testing.T) {
		dir := t.TempDir()
		n := installed(t, dir, img)
		packet := protocol.AuctionRecord{Record: *r, OpenSignature: selected.OpenSignature, SelectionSignature: selected.SelectionSignature}
		if _, err := n.SelectedInput(s, &packet, selected.Plan, r.Winner.Bid.SequencerIndex); err != nil {
			t.Fatal(err)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		n, err := OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = n.Close() }()
		if err := n.ObserveSignedOpen(&protocol.SignedOpen{Open: next.Open, Signature: next.OpenSignature}); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
			t.Fatal("accepted a retry after a verified Selection", err)
		}
		evidence, err := storage.ReadConflictEvidence(n.cl)
		if err != nil || !bytes.Contains(evidence, selected.SelectionSignature) || !bytes.Contains(evidence, next.OpenSignature) {
			t.Fatal("lost signed authorizations", err)
		}
	})
	t.Run("public Notice fences older direct delivery and fresh signing", func(t *testing.T) {
		n := installed(t, t.TempDir(), img)
		defer func() { _ = n.Close() }()
		if err := n.ObservePublicAuction(nil, &first); err != nil {
			t.Fatal(err)
		}
		packet := protocol.AuctionRecord{Record: *r, OpenSignature: selected.OpenSignature, SelectionSignature: selected.SelectionSignature}
		if raw, err := n.SelectedInput(s, &packet, selected.Plan, r.Winner.Bid.SequencerIndex); raw != nil || !errors.Is(err, consensus.ErrSupersededDelivery) {
			t.Fatalf("public Notice failed to fence the original direct window: %v", err)
		}
		unreconciled := validatorSigner(t, t.TempDir(), 1)
		defer func() { _ = unreconciled.Close() }()
		clock := testClock(r.Open.OpenTime)
		if raw, err := n.Produce(t.Context(), &clock, unreconciled, s, protocol.Quote{BidGwei: r.Winner.Bid.Amount}); raw != nil || err == nil {
			t.Fatalf("validator produced before reconciling an authenticated Notice: %v", err)
		}
		if body, _, err := unreconciled.Intent(r.Open.Height, protocol.OpenSigning, r.Open.Attempt); err != nil || body != nil {
			t.Fatalf("validator reserved an Open before reconciling an authenticated Notice: %v", err)
		}
	})
	t.Run("winner circuit", func(t *testing.T) {
		for _, conflict := range []string{"selection", "old notice"} {
			t.Run(conflict, func(t *testing.T) {
				dir := t.TempDir()
				n := installed(t, dir, img)
				receive := func(a protocol.PublicAuction) error {
					packet := protocol.AuctionRecord{Record: *r, OpenSignature: a.OpenSignature}
					packet.Selection, packet.SelectionSignature, packet.Recovery = a.Selection, a.SelectionSignature, a.Recovery
					_, err := n.SelectedInput(s, &packet, a.Plan, r.Winner.Bid.SequencerIndex)
					return err
				}
				wrongPlan := selected
				wrongPlan.Plan = nil
				if err := receive(wrongPlan); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("unverified plan accepted or caused safety halt", err)
				}
				var err error
				switch conflict {
				case "selection":
					err = receive(otherSel)
				case "old notice":
					if err := receive(first); err != nil {
						t.Fatal(err)
					}
					if err := receive(notice(2, later+10)); err != nil {
						t.Fatal(err)
					}
					if err := receive(first); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
						t.Fatal("old retransmission changed responsibility", err)
					}
					err = receive(notice(1, later+1))
				}
				if !errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("winner continued after authenticated conflict", err)
				}
				if err := n.Close(); err != nil {
					t.Fatal(err)
				}
				n, err = OpenNode(dir, img)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = n.Close() }()
				if err := receive(selected); !errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("restart resumed delivery", err)
				}
			})
		}
	})

	for _, tc := range []struct {
		name string
		a, b protocol.PublicAuction
	}{
		{"open", open, newOpen(open.Open.Attempt)},
		{"selection", selected, otherSel},
		{"retry-after-selection", next, selected},
		{"notice", first, notice(1, later+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			n := installed(t, dir, img)
			if err := n.ObservePublicAuction(&tc.a, &tc.b); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatalf("expected safety halt, got %v", err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			if err := n.Import(t.Context(), raw); !errors.Is(err, consensus.ErrSafetyHalt) || n.Head() != open.Open.Parent {
				t.Fatal("conflict did not stop installation after restart", err)
			}
			data, err := storage.ReadConflictEvidence(n.cl)
			if err != nil {
				t.Fatal(err)
			}
			var saved [2]protocol.PublicAuction
			if err := protocol.UnmarshalSSZ(&saved, data); err != nil {
				t.Fatal(err)
			}
			for i, want := range []*protocol.PublicAuction{&tc.a, &tc.b} {
				a, err := protocol.MarshalSSZ(&saved[i])
				if err != nil {
					t.Fatal(err)
				}
				b, err := protocol.MarshalSSZ(want)
				if err != nil || !bytes.Equal(a, b) {
					t.Fatal("signed evidence changed", err)
				}
			}
		})
	}
	t.Run("final record", func(t *testing.T) {
		if err := source.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		_, witness, err := source.Export(r.Open.Height)
		if err != nil {
			t.Fatal(err)
		}
		t.Run("validator responsibility", func(t *testing.T) {
			validator := validatorSigner(t, t.TempDir(), 1)
			defer func() { _ = validator.Close() }()
			n := installed(t, t.TempDir(), img)
			defer func() { _ = n.Close() }()
			if _, err := validator.SignOpen(t.Context(), &r.Open, nil); err != nil {
				t.Fatal(err)
			}
			for _, pending := range []bool{true, false} {
				if err := validator.SetBidIntakePending(r.Open, pending); err != nil {
					t.Fatal(err)
				}
			}
			draft := *r
			draft.Signature = nil
			materials, err := protocol.MarshalSSZ(&rolesigner.SelectionMaterials{Record: draft})
			if err != nil {
				t.Fatal(err)
			}
			clock := testClock(r.Selection.SignedTime)
			if _, _, err = validator.SignSelection(t.Context(), &r.Open, &r.Selection, materials, &clock); err != nil {
				t.Fatal(err)
			}
			if _, err := validator.SignNotice(t.Context(), &first.Recovery.Notice.Notice); err != nil {
				t.Fatal(err)
			}
			if _, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, validator, nil, nil); err == nil || n.Head() != r.Open.Parent {
				t.Fatal("result ignored validator's durable higher round", err)
			}
		})
		t.Run("conflicting signed Open evidence", func(t *testing.T) {
			validator := validatorSigner(t, t.TempDir(), 1)
			defer func() { _ = validator.Close() }()
			n := installed(t, t.TempDir(), img)
			defer func() { _ = n.Close() }()
			other := forged
			sig, err := validator.SignOpen(t.Context(), &other.Open, other.Plan)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, validator, nil, nil); !errors.Is(err, consensus.ErrSafetyHalt) || n.Head() != r.Open.Parent {
				t.Fatal("Result ignored a conflicting signed Open", err)
			}
			original, err := protocol.MarshalSSZ(&other.Open)
			if err != nil {
				t.Fatal(err)
			}
			evidence, err := storage.ReadConflictEvidence(n.cl)
			if err != nil || !bytes.Contains(evidence, original) || !bytes.Contains(evidence, sig) {
				t.Fatal("halt lost the original Open preimage or signature", err)
			}
		})
		// Retain the authenticated replay history while advancing the CL state
		// floor to H1, as on a Full node after its first local checkpoint.
		pruned := func(t *testing.T) *Node {
			t.Helper()
			post := *img
			activation := r.Open.ExecutionTime + 1
			post.Schedule = upgradeSchedule(t, img.Execution.Timestamp, activation, activation+100)
			n := installed(t, t.TempDir(), &post)
			t.Cleanup(func() { _ = n.Close() })
			if err := n.Import(t.Context(), raw); err != nil {
				t.Fatal(err)
			}
			snap := chainsnapshot.Base{Header: r.Header}
			if err := snap.CaptureNative(*n.native); err != nil {
				t.Fatal(err)
			}
			if err := collectSnapshotSources(&snap, n.History(), n.Head().H); err != nil {
				t.Fatal(err)
			}
			base, err := n.authenticateSnapshot(&snap, chainsnapshot.Trust{}, checkpoint.VerifiedAccepted{StateAnchor: n.Head().Anchor(protocol.OutboxCheckpoint{})}, false)
			if err != nil {
				t.Fatal(err)
			}
			n.useBase(base)
			if _, err = n.NativeAtHead(r.Open.Parent); err == nil {
				t.Fatal("retained old role state")
			}
			return n
		}
		t.Run("observed before release", func(t *testing.T) {
			dir := t.TempDir()
			n := installed(t, dir, img)
			alternate := r.Header
			alternate.ExecutionTime++
			alternate.Time = max(alternate.Time, alternate.ExecutionTime)
			h := protocol.SignedHeader{Header: alternate, Signature: auctionTestSignature(t, v, protocol.ResultSigning, &alternate)}
			if err := n.ObserveNextHeader(h, nil); err != nil {
				t.Fatal(err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			post := *img
			schedule, err := protocol.NewSchedule(1, img.Execution.Timestamp, []protocol.ProtocolUpgrade{{Timestamp: alternate.ExecutionTime, Version: 2}})
			if err != nil {
				t.Fatal(err)
			}
			post.Schedule = schedule
			n, err = OpenNode(dir, &post)
			if err != nil {
				t.Fatal(err)
			}
			if err := n.Import(t.Context(), raw); err == nil || !strings.Contains(err.Error(), "unsupported protocol version 2") || n.Halted() || n.Head() != r.Open.Parent {
				t.Fatal("unsupported observation changed installed history", err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n, err = OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			if n.Halted() || n.observed == nil || n.observed.Header != alternate || !bytes.Equal(n.observed.Signature, h.Signature) {
				t.Fatal("release conflict changed observed evidence")
			}
			if err := n.Import(t.Context(), raw); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatal("revalidated conflict missed", err)
			}
		})
		t.Run("late notice after Accepted recovery", func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			defer func() { _ = n.Close() }()
			input, err := r.ReplayInputs()
			if err != nil {
				t.Fatal(err)
			}
			if err = n.ApplyAcceptedReplay(t.Context(), &input); err != nil {
				t.Fatal(err)
			}
			if _, err = n.signingReplay(r.Open.Height); err == nil {
				t.Fatal("offline recovery authorized signing")
			}
			if err = n.ObserveInstalledAuction(&first); err == nil || n.Halted() {
				t.Fatal("a scratch replay digest authorized a conflict", err)
			}
			// The same input in an observer-approved interval can establish
			// equivocation but cannot advance a signer's journal.
			observer := installed(t, t.TempDir(), img)
			defer func() { _ = observer.Close() }()
			observer.coordinator.VerifyFinality = fixtureObserver
			m, _, err := da.BuildBatch([][]byte{raw}, img.Schedule)
			if err != nil {
				t.Fatal(err)
			}
			manifests := da.SettledManifests{m}
			commitment, err := manifests.ID()
			if err != nil {
				t.Fatal(err)
			}
			head := source.Head()
			box, err := source.InstalledOutbox(head)
			if err != nil {
				t.Fatal(err)
			}
			f := protocol.FinalizedRange{ID: common.Hash{1}, RegisteredID: common.Hash{2}, Head: head.BlockAnchor(), BatchCommitment: commitment, Outbox: &box}
			if err := observer.PublishSettlement(protocol.SettlementFacts{Network: img.NetworkInstanceID(), Genesis: img.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: &f.Head, FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}); err != nil {
				t.Fatal(err)
			}
			if err := observer.InstallFinalizedRange(t.Context(), manifests, func(uint64) (EvidenceHeight, error) {
				return EvidenceHeight{Record: input, Witness: witness}, nil
			}, false); err != nil {
				t.Fatal(err)
			}
			if _, err := observer.signingReplay(r.Open.Height); err == nil {
				t.Fatal("observer authorized signing")
			}
			if err = observer.ObserveInstalledAuction(&first); !errors.Is(err, consensus.ErrSafetyHalt) || !observer.Halted() {
				t.Fatal("missed historical conflict", err)
			}
		})
		t.Run("installed release conflict", func(t *testing.T) {
			dir := t.TempDir()
			n := installed(t, dir, img)
			if err := n.Import(t.Context(), raw); err != nil {
				t.Fatal(err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			post := *img
			schedule, err := protocol.NewSchedule(1, img.Execution.Timestamp, []protocol.ProtocolUpgrade{{Timestamp: r.Open.ExecutionTime, Version: 2}})
			if err != nil {
				t.Fatal(err)
			}
			post.Schedule = schedule
			if bad, err := OpenNode(dir, &post); err == nil {
				_ = bad.Close()
				t.Fatal("opened incompatible history")
			} else if !strings.Contains(err.Error(), fmt.Sprintf("network %x H=1 Attempt=1 T_exec=%d signed V1 scheduled V2", r.Open.NetworkInstanceID, r.Open.ExecutionTime)) {
				t.Fatal("incomplete schedule conflict", err)
			}
		})
		t.Run("unsupported signed result at installed height", func(t *testing.T) {
			post := *img
			alternate := r.Header
			alternate.ExecutionTime++
			alternate.Time = max(alternate.Time, alternate.ExecutionTime)
			schedule, err := protocol.NewSchedule(1, img.Execution.Timestamp, []protocol.ProtocolUpgrade{{Timestamp: alternate.ExecutionTime, Version: 2}})
			if err != nil {
				t.Fatal(err)
			}
			post.Schedule = schedule
			n := installed(t, t.TempDir(), &post)
			defer func() { _ = n.Close() }()
			if err := n.Import(t.Context(), raw); err != nil {
				t.Fatal(err)
			}
			h := protocol.SignedHeader{Header: alternate, Signature: auctionTestSignature(t, v, protocol.ResultSigning, &alternate)}
			if err := n.CheckInstalledHeader(h); err == nil || errors.Is(err, consensus.ErrInvalidSignedHeader) || n.Halted() || n.Head() != source.Head() {
				t.Fatal("unsupported header changed installed evidence or penalized its sender", err)
			}
		})
		t.Run("cross-version conflict after checkpoint", func(t *testing.T) {
			n := pruned(t)
			alternate := r.Header
			alternate.ExecutionTime++
			alternate.Time = max(alternate.Time, alternate.ExecutionTime)
			h := protocol.SignedHeader{Header: alternate, Signature: r.Signature}
			if err := n.CheckInstalledHeader(h); !errors.Is(err, consensus.ErrInvalidSignedHeader) || n.Halted() {
				t.Fatal("accepted unsigned time change", err)
			}
			h.Signature = auctionTestSignature(t, v, protocol.ResultSigning, &alternate)
			if err := n.CheckInstalledHeader(h); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != source.Head() {
				t.Fatal("lost conflict after activation", err)
			}
		})
		t.Run("delayed notice after checkpoint", func(t *testing.T) {
			n := pruned(t)
			if err := n.ObserveInstalledAuction(&first); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != source.Head() {
				t.Fatal("lost delayed notice after activation", err)
			}
		})
		t.Run("delayed notice", func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			defer func() { _ = n.Close() }()
			if err := n.Import(t.Context(), raw); err != nil {
				t.Fatal(err)
			}
			if err := n.ObserveInstalledAuction(&selected); err != nil || n.Halted() {
				t.Fatal("duplicate Selection changed installed height", err)
			}
			bad := first
			forged := *first.Recovery.Notice
			forged.OriginalHeightValidatorSignature = bytes.Clone(forged.OriginalHeightValidatorSignature)
			forged.OriginalHeightValidatorSignature[10] ^= 1
			bad.Recovery.Notice = &forged
			if err := n.ObserveInstalledAuction(&bad); err == nil || n.Halted() {
				t.Fatal("unverified late Notice was usable as conflict evidence", err)
			}
			if err := n.ObserveInstalledAuction(&first); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != source.Head() {
				t.Fatal("authenticated late conflicting Notice did not halt", err)
			}
		})
		for name, evidence := range map[string]protocol.PublicAuction{
			"late competing Selection": otherSel, "late selected retry": newAttempt, "late retry Open": next,
		} {
			t.Run(name, func(t *testing.T) {
				n := installed(t, t.TempDir(), img)
				defer func() { _ = n.Close() }()
				if err := n.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
				if err := n.ObserveInstalledAuction(&open); err != nil || n.Halted() {
					t.Fatal("original Open conflicts", err)
				}
				bad := evidence
				if evidence.Winner == nil {
					bad.OpenSignature = open.OpenSignature
				} else {
					bad.SelectionSignature = selected.SelectionSignature
				}
				if err := n.ObserveInstalledAuction(&bad); err == nil || n.Halted() {
					t.Fatal("forged evidence accepted", err)
				}
				if err := n.ObserveInstalledAuction(&evidence); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != source.Head() {
					t.Fatal("missed round-zero conflict", err)
				}
			})
		}
		for _, tc := range []struct {
			name    string
			auction protocol.PublicAuction
		}{
			{"delayed conflicting Selection", otherSel},
			{"delayed Selection from later attempt", newAttempt},
		} {
			t.Run(tc.name, func(t *testing.T) {
				n := installed(t, t.TempDir(), img)
				defer func() { _ = n.Close() }()
				if err := n.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
				conflict := withNotice(tc.auction, 1, tc.auction.Selection.RevealDeadline+1)
				forged := conflict
				forged.SelectionSignature = selected.SelectionSignature
				if err := n.ObserveInstalledAuction(&forged); err == nil || n.Halted() {
					t.Fatal("forged Selection triggered a halt", err)
				}
				if err := n.ObserveInstalledAuction(&conflict); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || n.Head() != source.Head() {
					t.Fatal("authenticated late Selection conflict did not halt", err)
				}
			})
		}
		t.Run("retained Notice guards signed import without gossip cache", func(t *testing.T) {
			dir := t.TempDir()
			n := installed(t, dir, img)
			if err := n.ObservePublicAuction(nil, &first); err != nil {
				t.Fatal(err)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = n.Close() }()
			verifier, proof, _ := installedTestRange(t, source, r.Header.Height, r.Header.Height)
			unavailable := errors.New("missing replay inputs")
			load := func(uint64) (EvidenceHeight, error) { return EvidenceHeight{}, unavailable }
			if err := n.InstallSignatureRange(t.Context(), verifier, &proof, load); !errors.Is(err, unavailable) || n.Halted() || n.Head() != r.Open.Parent {
				t.Fatal("incomplete proof mishandled the retained Notice", err)
			}
			if _, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, nil, nil, nil); !errors.Is(err, consensus.ErrSafetyHalt) || n.Head() != r.Open.Parent {
				t.Fatal("signed import lost a verified Notice across restart", err)
			}
		})
		t.Run("retained Notice checks round-zero snapshots", func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			defer func() { _ = n.Close() }()
			for _, a := range []*protocol.PublicAuction{&first, &selected} {
				if err := n.ObservePublicAuction(nil, a); err != nil {
					t.Fatal(err)
				}
			}
			if err := n.ObservePublicAuction(nil, &otherSel); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatal("round-zero snapshot bypassed the retained Selection", err)
			}
		})

		for _, route := range []string{"public notice", "private notice", "conflicting selection"} {
			t.Run(route, func(t *testing.T) {
				dir := t.TempDir()
				n := installed(t, dir, img)
				var signer *rolesigner.Signer
				observed := &first
				switch route {
				case "private notice":
					signer, observed = s, nil
					packet := protocol.AuctionRecord{Record: *r, OpenSignature: selected.OpenSignature, SelectionSignature: selected.SelectionSignature}
					packet.Recovery = notice(2, later+10).Recovery
					if _, err := n.SelectedInput(s, &packet, first.Plan, r.Winner.Bid.SequencerIndex); err != nil {
						t.Fatal(err)
					}
				case "conflicting selection":
					observed = &otherSel
				}
				invalid := *r
				invalid.Signature = bytes.Clone(invalid.Signature)
				invalid.Signature[0] ^= 1
				bad, err := protocol.MarshalSSZ(&invalid)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: bad}, nil, signer, observed, nil); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("unauthenticated result accepted as conflict", err)
				}
				if got, err := n.VerifyAuctionWitness(t.Context(), raw, witness, nil, &selected); err != nil || got != source.Head() {
					t.Fatal("result disagreed with original Selection", err)
				}
				if _, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, nil, signer, observed, nil); !errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("result ignored prior signed authorization", err)
				}
				if err := n.Close(); err != nil {
					t.Fatal(err)
				}
				n, err = OpenNode(dir, img)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = n.Close() }()
				if err := n.Import(t.Context(), raw); !errors.Is(err, consensus.ErrSafetyHalt) || n.Head() != r.Open.Parent {
					t.Fatal("restart installed result after conflict", err)
				}
				evidence, err := storage.ReadConflictEvidence(n.cl)
				if err != nil || !bytes.HasSuffix(evidence, raw) {
					t.Fatal("original signed result missing from conflict evidence", err)
				}
			})
		}
	})

}

// Both auctions have the same signed winner and different timely, eligible runner-up bids.
func TestLosingBidDoesNotChangePublication(t *testing.T) {
	img := testgenesis.Approved(t)
	type publication struct {
		selection              protocol.SignDigest
		body, authentication   common.Hash
		record, snapshot, blob string
	}
	var first publication
	for _, amount := range []uint64{1, 2} {
		f := newRequestNodes(t, img)
		var snapshot []byte
		f.publish = func(a protocol.PublicAuction) {
			if a.Winner == nil {
				return
			}
			receipts, err := f.val.BidReceipts(a.Open)
			if err != nil || len(receipts) != 2 || receipts[0].Bid.Amount != amount {
				t.Fatalf("frozen local receipts: %v, %v", len(receipts), err)
			}
			swapped := a
			swapped.Winner = &receipts[0]
			if err := f.replica.VerifyPublicAuction(&swapped); err == nil || err.Error() != "selection differs from winner or deadline" {
				t.Fatalf("substituted eligible bid: %v", err)
			}
			snapshot, err = protocol.MarshalSSZ(&a)
			if err != nil {
				t.Fatal(err)
			}
		}
		f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: amount}}, consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 3}})
		raw := f.steps[0].Record
		r, err := protocol.DecodeRecord(raw)
		if err != nil || r.Winner.Bid.SequencerIndex != 0 || len(snapshot) == 0 {
			t.Fatal("missing selected winner", err)
		}
		digest, err := protocol.SigningDigest(protocol.SelectionSigning, &r.Selection)
		if err != nil {
			t.Fatal(err)
		}
		m, blobs, err := da.BuildBatch([][]byte{raw}, f.n.image.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		if len(blobs) != 1 {
			t.Fatalf("expected one published blob, got %d", len(blobs))
		}
		got := publication{
			selection: digest, body: r.Header.BodyRoot, authentication: m.AuthListCommitment,
			record: string(raw), snapshot: string(snapshot), blob: string(blobs[0][:]),
		}
		if amount == 1 {
			first = got
		} else if got != first {
			t.Fatal("runner-up changed a signed record, snapshot, published blob or commitment")
		}
	}
}
