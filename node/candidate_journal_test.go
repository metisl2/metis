package node

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/consensus"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestProductionPendingRepresentation(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		name := "same header"
		if conflict {
			name = "different signed header"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			img := testgenesis.Approved(t)
			n := installed(t, t.TempDir(), img)
			v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, t.TempDir(), 2)
			defer func() { sample.Check(t, errors.Join(v.Close(), s.Close(), n.Close())) }()
			before := n.Head()
			clock := testClock(before.Time + 1)
			input := workload(t, n)
			if conflict {
				input.BidGwei--
			}
			local, err := n.Produce(ctx, &clock, v, s, input)
			sample.Check(t, err)
			pending := candidateBundle(t).Record
			if !conflict {
				pending = alternativeResult(t, local)
			}
			r, err := protocol.DecodeRecord(pending)
			sample.Check(t, err)
			verified, err := n.round().Verify(ctx, r)
			sample.Check(t, err)
			sample.Check(t, n.prepareRecord(pending, r.Open.PublicationPlan, verified.Head.ExecutionRoot))
			var stages int
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				stages++
				if p != protocol.ResultSigning || stage != "intent" || stages != 1 || conflict {
					t.Errorf("unexpected %s %s", p, stage)
				}
			}
			id := "pending-alternate"
			if conflict {
				id = "pending-conflict"
			}
			var got []byte
			err = measureCandidate(t, id, func() error {
				var e error
				got, e = n.ResumeSignedResult(ctx, v)
				return e
			})
			saved, e := storage.PendingRecord(n.cl)
			sample.Check(t, e)
			if !bytes.Equal(saved, pending) || n.Head() != before || n.Halted() != conflict {
				t.Fatal("changed pending decision", err)
			}
			sample.Save(t, id, []any{got, saved, n.Head(), n.Halted(), stages})
			if conflict {
				sample.Rejection(t, id, err, storage.ErrConflictingSigningIntent)
				if got != nil || !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) {
					t.Fatal("lost conflict", err)
				}
				evidence, e := storage.HasConflictEvidence(n.cl)
				sample.Check(t, e)
				if evidence {
					t.Fatal("manufactured import evidence for a signing history conflict")
				}
				return
			}
			sample.Check(t, err)
			if stages != 1 || !bytes.Equal(got, pending) || bytes.Equal(got, local) {
				t.Fatal("replaced WAL response")
			}
			sample.Check(t, n.Import(ctx, got))
			installed, e := storage.ReadSignedRecord(n.cl, 1)
			sample.Check(t, e)
			if !bytes.Equal(installed, pending) || n.Head() != verified.Head {
				t.Fatal("installed wrong representation")
			}
		})
	}
}

// The committed key fails decoding before the proof is consulted. A party
// with its own sealed Result must still match every retained witness byte.
func TestDeliveryUnusedProof(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	ctx := t.Context()
	dir := t.TempDir()
	v := validatorSigner(t, dir, 1)
	defer func() { sample.Check(t, v.Close()) }()
	invalid := []byte{0x01}
	user, err := crypto.ToECDSA(common.LeftPadBytes([]byte{40}, 32))
	sample.Check(t, err)
	owner := crypto.PubkeyToAddress(user.PublicKey)
	admin, err := crypto.ToECDSA(common.LeftPadBytes([]byte{4}, 32))
	sample.Check(t, err)
	f.normal(
		f.tx(3, crypto.PubkeyToAddress(admin.PublicKey), 40_000_000, ""),
		f.tx(3, owner, 20_001_000, ""),
		f.tx(4, f.n.frozen.Hub, 0, "authorizeSequencerCreation", owner),
		f.tx(40, f.n.frozen.Hub, 1000, "createSequencer", fixtureAddress(f.other), uint64(1000), hubKeyReveal{f.keyID(invalid), fixtureAddress(f.other), new(big.Int)}))
	refs, w := revealInputs(t, f.n.image.NetworkInstanceID(), []revealFixture{{Sequence: 1, Algorithm: protocol.MLDSA65Algorithm, PublicKey: invalid, Proof: []byte{11}}})
	input, err := protocol.MarshalSSZ(&protocol.CandidateInput{KeyReveals: refs})
	sample.Check(t, err)
	offer := f.committedCandidate(0, f.seq, input, common.Hash{}, w...)
	wire, err := f.n.ProduceBlock(ctx, &f.clock, v, Production{Offers: []consensus.Offer{offer}})
	sample.Check(t, err)
	r, err := protocol.DecodeRecord(wire)
	sample.Check(t, err)
	fault, err := r.Decision.KeyRevealFault()
	sample.Check(t, err)
	if fault == nil || fault.Stage != protocol.KeyRevealFaultPublicKey {
		t.Fatal("wrong attribution", fault)
	}
	h := r.Header.Height
	at, receipt, err := v.ReceivedDelivery(h, 0)
	sample.Check(t, err)
	sample.Check(t, f.other.StoreReceivedDelivery(h, 0, at, receipt))
	r.KeyRevealWitnesses[0].Proof[0] ^= 1
	verified, err := f.n.round().Verify(ctx, r)
	sample.Check(t, err)
	signed, err := verified.Replay.BindRecord(r)
	sample.Check(t, err)
	for _, validator := range []bool{false, true} {
		sample.Check(t, f.other.CheckResultAuthorization(signed, validator, func(*protocol.DeliveryAuthorization) error { return nil }, func([]byte) error { t.Fatal("unused proof halted import"); return nil }))
	}
	if got, err := f.n.ResumeSignedResult(ctx, v); err != nil || !bytes.Equal(got, wire) {
		t.Fatal("lost sealed response", err)
	}
	sample.Check(t, v.Close())
	db, err := storage.OpenSignerJournal(dir)
	sample.Check(t, err)
	changed, err := protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: input, KeyRevealWitnesses: r.KeyRevealWitnesses})
	sample.Check(t, err)
	sample.Check(t, db.Delete(receivedDeliveryKey(h, 0)))
	sample.Check(t, storage.StoreReceivedDelivery(db, h, 0, at, changed))
	sample.Check(t, db.Close())
	v = validatorSigner(t, dir, 1)
	got, err := f.n.ResumeSignedResult(ctx, v)
	if got != nil || !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !strings.Contains(err.Error(), "durable delivery witness") || !f.n.Halted() {
		t.Fatal("accepted changed local proof", err)
	}
}
