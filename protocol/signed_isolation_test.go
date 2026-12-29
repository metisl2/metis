package protocol

import (
	"bytes"
	"sync"
	"testing"

	"github.com/metisl2/metis/internal/testarchive"
	sample "github.com/metisl2/metis/internal/testcandidate"
)

func TestCandidateAttribution(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")[1]
	m, err := DecodeSignedRecord(raw)
	sample.Check(t, err)
	r, err := DecodeRecord(raw)
	sample.Check(t, err)
	want := r.Winner.Descriptor
	snapshot, err := r.SnapshotCandidate()
	sample.Check(t, err)
	encoded, err := MarshalSSZ(&CandidateDelivery{OriginalInput: r.OriginalInput})
	sample.Check(t, err)
	data, _, err := DecodeDeliveryInput(encoded, want)
	sample.Check(t, err)
	clear(encoded)
	clear(r.OriginalInput)
	r.OriginalInput = nil
	for _, input := range []CandidateBytes{m.CandidateBytes(), data, snapshot.data} {
		c, err := input.OpenFor(r)
		sample.Check(t, err)
		if c.Descriptor() != want || !c.EqualOriginal(m.record.OriginalInput) {
			t.Fatal("candidate changed with external bytes")
		}
		f, err := c.Replay(r)
		sample.Check(t, err)
		r.Winner.Descriptor.OriginalBytesHash[0] ^= 1
		if _, err := input.OpenFor(r); err == nil {
			t.Fatal("opened with a different descriptor")
		}
		if _, err := f.Candidate().Replay(r); err == nil {
			t.Fatal("replayed with a different descriptor")
		}
		r.Winner.Descriptor = want
	}
	if !m.MatchesSelection(r) || !m.MatchesWitnessPrefix(r.KeyRevealWitnesses) || !m.SameWitnesses(SnapshotSignedRecord(r)) {
		t.Fatal("identical signing materials differ")
	}
	r.Winner.Signature[0] ^= 1
	if m.MatchesSelection(r) || m.SameWitnesses(SnapshotSignedRecord(r)) {
		t.Fatal("changed winning signature")
	}
	if m.WitnessCount() == 0 || m.MatchesWitnessPrefix(nil) {
		t.Fatal("missing witness")
	}
	r.KeyRevealWitnesses[0].Proof[0] ^= 1
	if m.MatchesWitnessPrefix(r.KeyRevealWitnesses) {
		t.Fatal("changed witness")
	}
	ctx := m.BuildContext()
	input, payload, err := ctx.TakeValidatorPayload(bytes.Clone(m.record.OriginalInput))
	sample.Check(t, err)
	root, err := HashTreeRoot(&ctx)
	sample.Check(t, err)
	if payload != PayloadCommitment(Hash(root), want, nil) || input.describe() != want {
		t.Fatal("validator commitment")
	}
	ctx.MaxCandidateBytes = want.OriginalByteLength - 1
	if _, _, err := ctx.TakeValidatorPayload(bytes.Clone(m.record.OriginalInput)); err == nil {
		t.Fatal("exceeded build limit")
	}
}

func TestSignedMaterialIsolation(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")[1]
	input := bytes.Clone(raw)
	sealed, err := DecodeSignedRecord(input)
	sample.Check(t, err)
	clear(input)
	if sealed.native.Public().Kind() != 0 {
		t.Fatal("opened before selection")
	}
	opened, err := sealed.Open()
	sample.Check(t, err)
	f := opened.Native()
	if &f.original()[0] != &sealed.record.OriginalInput[0] {
		t.Fatal("duplicated original")
	}
	external, err := DecodeRecord(raw)
	sample.Check(t, err)
	bound, err := f.BindRecord(external)
	sample.Check(t, err)
	if &bound.record.OriginalInput[0] != &f.original()[0] {
		t.Fatal("retained independent raw")
	}
	external.OriginalInput[0] ^= 1
	if _, err := f.BindRecord(external); err == nil {
		t.Fatal("mismatched original")
	}
	external.OriginalInput[0] ^= 1
	external.Header.Height++
	if _, err := f.BindRecord(external); err == nil {
		t.Fatal("mismatched header")
	}
	external.Header.Height--
	external.Selection.SignedTime++
	if _, err := f.BindRecord(external); err == nil {
		t.Fatal("mismatched body")
	}
	corrupt := func(r *Record) {
		clear(r.Signature)
		clear(r.Winner.Signature)
		for _, key := range r.SignerKeys {
			clear(key.PublicKey)
		}
		for _, side := range r.KeyRevealWitnesses {
			clear(side.Proof)
			clear(side.PublicKey)
		}
		clear(r.OriginalInput)
	}
	external.Selection.SignedTime--
	snapshot := SnapshotSignedRecord(external)
	attached, err := snapshot.WithReplay(f)
	sample.Check(t, err)
	if &attached.record.OriginalInput[0] != &f.original()[0] {
		t.Fatal("kept independent candidate after attachment")
	}
	taken, err := TakeSignedRecord(external)
	sample.Check(t, err)
	if external.OriginalInput != nil || external.Signature != nil || external.SignerKeys != nil || external.KeyRevealWitnesses != nil {
		t.Fatal("retained writable fields after transfer")
	}
	clone := snapshot.Record()
	snap, err := SnapshotSignedRecord(clone).Open()
	sample.Check(t, err)
	corrupt(clone)
	response := bytes.Clone(snap.record.Signature)
	signed := snap.WithSignature(response)
	clear(response)
	var wg sync.WaitGroup
	for _, rec := range []SignedRecord{bound, opened, attached, taken, snap, signed} {
		for range 4 {
			wg.Go(func() {
				header := rec.SignedHeader()
				clear(header.Signature)
				for _, w := range rec.KeyRevealWitnesses() {
					clear(w.PublicKey)
					clear(w.Proof)
				}
				keys := rec.SignerKeys()
				for _, key := range keys {
					clear(key.PublicKey)
				}
				clear(keys)
				fields := rec.Fields()
				if len(fields.OriginalInput) > 0 {
					t.Error("candidate leaked")
				}
				corrupt(&fields)
				out := rec.Record()
				corrupt(out)
				wire, e := rec.MarshalSSZ()
				if e != nil || !bytes.Equal(raw, wire) {
					t.Error("mutable alias", e)
				}
				if equal, e := rec.MatchesWire(raw); e != nil || !equal {
					t.Error(e)
				}
				clear(wire)
				if equal, e := rec.MatchesWire(wire); e != nil || equal {
					t.Error(e)
				}
				if !rec.Native().Equal(f) {
					t.Error("changed replay")
				}
			})
		}
	}
	wg.Wait()
}

func TestSignedResultWire(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")[1]
	m, err := DecodeSignedRecord(raw)
	sample.Check(t, err)
	r := m.Record()
	notice := &SignedRecoveryNotice{OriginalHeightValidatorSignature: NativeSignature{4, 5, 6}}
	notice.Notice.RecoveryRound = 1
	for _, recovery := range []DeliveryRecovery{{}, {RecoveryRound: 1, Notice: notice}} {
		want, err := MarshalSSZ(&ResultMaterials{Recovery: recovery, Record: *r})
		sample.Check(t, err)
		got, err := m.MarshalResult(recovery)
		sample.Check(t, err)
		if !bytes.Equal(got, want) {
			t.Fatal("changed sealed Result bytes")
		}
		a := AuctionRecord{Record: *r, Recovery: recovery, OpenSignature: NativeSignature{1}, SelectionSignature: NativeSignature{2}}
		checkResultConflict(t, a.PublicAuction([]byte{3}), m, r)
		checkResultConflict(t, DeliveryAuthorization{Open: SignedOpen{a.Open, a.OpenSignature}, Selected: a.SignedSelection(), Recovery: recovery}, m, r)
	}
}

func checkResultConflict[T PublicAuction | DeliveryAuthorization](t *testing.T, observed T, m SignedRecord, r *Record) {
	t.Helper()
	want, err := MarshalSSZ(&struct {
		Observed T
		Result   Record
	}{observed, *r})
	sample.Check(t, err)
	got, err := MarshalResultConflict(&observed, m)
	sample.Check(t, err)
	if !bytes.Equal(got, want) {
		t.Fatal("changed Result conflict evidence")
	}
}

func BenchmarkSealedResult(b *testing.B) {
	r := benchmarkDelivery(b, 256, 0)
	resizeRecord(b, r, sizedCandidate(b, 8, MaxCandidateBytes, 1))
	m, err := TakeSignedRecord(r)
	sample.Check(b, err)
	legacy := &ResultMaterials{Record: m.record}
	want, err := MarshalSSZ(legacy)
	sample.Check(b, err)
	for _, name := range []string{"nested", "wire"} {
		b.Run(name, func(b *testing.B) {
			var got []byte
			for b.Loop() {
				if name == "nested" {
					got, err = MarshalSSZ(legacy)
				} else {
					got, err = m.MarshalResult(legacy.Recovery)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			if !bytes.Equal(got, want) {
				b.Fatal("wire mismatch")
			}
		})
	}
}
