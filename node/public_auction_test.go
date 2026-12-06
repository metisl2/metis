package node

import (
	"bytes"
	"errors"
	"testing"

	"github.com/metisl2/metis/internal/testsigner"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

func auctionTestSignature[T any](t *testing.T, signer *rolesigner.Signer, p protocol.SigningPurpose, value *T) protocol.NativeSignature {
	t.Helper()
	d, err := protocol.SigningDigest(p, value)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := testsigner.Sign(d[:], fixtureFor(signer).key)
	if err != nil {
		t.Fatal(err)
	}
	return protocol.NativeSignature(sig)
}

func TestPublicAuctionConflict(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	source := installed(t, t.TempDir(), img)
	defer func() { _ = source.Close() }()
	v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, t.TempDir(), 2)
	defer func() { _ = v.Close(); _ = s.Close() }()
	var open, selected protocol.PublicAuction
	source.OnPublicAuction = func(a protocol.PublicAuction) {
		if len(a.Bids) == 0 {
			open = a
		} else {
			selected = a
		}
	}
	clock := testClock(source.Head().Time + 1)
	raw, err := source.Produce(t.Context(), &clock, v, s, protocol.Input{BidGwei: 1})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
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
	notice := func(round, at uint64) protocol.PublicAuction {
		a := selected
		n, err := consensus.RecoveryNotice(r, round, at)
		if err != nil {
			t.Fatal(err)
		}
		sig := auctionTestSignature(t, v, protocol.NoticeSigning, &n)
		a.Recovery = protocol.DecisionRecovery{DecisionRecoveryRound: round, ActualRecoveryNotice: &protocol.SignedRecoveryNotice{Notice: n, OriginalHeightValidatorSignature: sig[:]}}
		return a
	}
	later := selected.Selection.RevealDeadline + 1
	first := notice(1, later)
	forged := newOpen(open.Open.Attempt)
	forged.OpenSignature = open.OpenSignature
	if err := source.ObservePublicAuction(&open, &forged); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("unauthenticated Open caused conflict or passed verification", err)
	}
	for _, pair := range [][2]protocol.PublicAuction{{open, next}, {open, selected}, {selected, selected}, {selected, first}, {first, notice(2, later+10)}} {
		if err := source.ObservePublicAuction(&pair[0], &pair[1]); err != nil {
			t.Fatal("compatible signed observations", err)
		}
	}
	for _, stale := range [][2]protocol.PublicAuction{{next, open}, {notice(2, later+10), first}} {
		if err := source.ObservePublicAuction(&stale[0], &stale[1]); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
			t.Fatal("stale signed auction accepted or halted", err)
		}
	}
	t.Run("winner circuit", func(t *testing.T) {
		for _, conflict := range []string{"selection", "old notice"} {
			t.Run(conflict, func(t *testing.T) {
				dir := t.TempDir()
				n := installed(t, dir, img)
				receive := func(a protocol.PublicAuction) error {
					packet := *r
					packet.Selection, packet.SelectionSignature, packet.Body.Recovery = a.Selection, a.SelectionSignature, a.Recovery
					_, err := n.SelectedInput(s, &packet, a.Plan, r.Bid.SequencerIndex)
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
			if _, err := validator.SignNotice(t.Context(), &first.Recovery.ActualRecoveryNotice.Notice); err != nil {
				t.Fatal(err)
			}
			if _, err := n.VerifyAuctionWitness(t.Context(), raw, witness, validator, nil); err == nil || n.Head() != r.Open.Parent {
				t.Fatal("result ignored validator's durable higher round", err)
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
					packet := *r
					packet.Body.Recovery = notice(2, later+10).Recovery
					if _, err := n.SelectedInput(s, &packet, first.Plan, r.Bid.SequencerIndex); err != nil {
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
				if _, err := n.VerifyAuctionWitness(t.Context(), bad, witness, signer, observed); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("unauthenticated result accepted as conflict", err)
				}
				if got, err := n.VerifyAuctionWitness(t.Context(), raw, witness, nil, &selected); err != nil || got != source.Head() {
					t.Fatal("result disagreed with original Selection", err)
				}
				if _, err := n.VerifyAuctionWitness(t.Context(), raw, witness, signer, observed); !errors.Is(err, consensus.ErrSafetyHalt) {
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
