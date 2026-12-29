package storage

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/internal/testarchive"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/protocol"
)

// Distinct scopes and payloads calibrate the physical row probes separately
// from the signing APIs, including iteration and the direct retirement Has.
func TestCandidateSlotControl(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { sample.Check(t, db.Close()) }()
	slot := NewSigningSlot(protocol.BidSigning, 23, 7, 41)
	sample.Check(t, db.Put(slot.intentKey(), []byte{1, 2, 3}))
	sample.Check(t, db.Put(slot.signatureKey(), []byte{4, 5}))
	sample.Begin("control-slots")
	defer sample.End()
	body, err := slot.readRawIntent(db)
	sample.Check(t, err)
	sig, err := slot.ReadSignature(db)
	sample.Check(t, err)
	if !bytes.Equal(body, []byte{1, 2, 3}) || sig == nil || !bytes.Equal(*sig, []byte{4, 5}) {
		t.Fatal("wrong journal payload")
	}
	var quotes []uint64
	for price, e := range BidIntentQuotes(db, 23, 7) {
		sample.Check(t, e)
		quotes = append(quotes, price)
	}
	if len(quotes) != 1 || quotes[0] != 41 {
		t.Fatal(quotes)
	}
	key := slot.signatureKey()
	sample.Check(t, checkRetiredSlot(db, protocol.BidSigning, key[len(NewSigningSlot(protocol.BidSigning, 23).key):], key, nil, nil))
}

func candidateRow(t testing.TB, raw []byte) (ethdb.Database, ReplayRow, *protocol.Record) {
	t.Helper()
	r, err := protocol.DecodeRecord(raw)
	sample.Check(t, err)
	f, err := r.NativeReplay()
	sample.Check(t, err)
	db := rawdb.NewMemoryDatabase()
	t.Cleanup(func() { sample.Check(t, db.Close()) })
	network := protocol.NetworkInstanceID(r.Header.NetworkInstanceID)
	store := NewPublicKeyStore(db, network)
	for _, key := range r.SignerKeys {
		sample.Check(t, store.Put(key.Algorithm, key.ID(network), key.PublicKey))
	}
	sample.Check(t, StoreNativeReplay(db, f, r))
	row, err := LoadReplay(db, r.Header.Height)
	sample.Check(t, err)
	return db, row, r
}

type reusedReader struct {
	ethdb.KeyValueReader
	buffer []byte
}

func (r *reusedReader) Get(k []byte) ([]byte, error) {
	v, err := r.KeyValueReader.Get(k)
	clear(r.buffer)
	r.buffer = append(r.buffer[:0], v...)
	return r.buffer, err
}

func TestStoredSignedMaterials(t *testing.T) {
	records := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")
	fault := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidKeyReveal.json")[2]
	for _, tc := range []struct {
		id      string
		raw     []byte
		reveals int
	}{{"inline", records[1], 1}, {"normal", records[2], 2}, {"fault", fault, 16}} {
		t.Run(tc.id, func(t *testing.T) {
			db, row, want := candidateRow(t, tc.raw)
			reader := &reusedReader{KeyValueReader: db, buffer: make([]byte, 0, protocol.MaxRecordBytes)}
			r, err := LoadSignedRecord(reader, row)
			sample.Check(t, err)
			clear(reader.buffer)
			wire, err := r.MarshalSSZ()
			sample.Check(t, err)
			if !bytes.Equal(wire, tc.raw) {
				t.Fatal("a later Get changed a retained key or proof")
			}
			opened, err := LoadSignedMaterials(reader, row)
			sample.Check(t, err)
			clear(reader.buffer)
			fields := opened.Fields()
			if len(fields.SignerKeys) != 2 || len(fields.KeyRevealWitnesses) != tc.reveals || !opened.Native().Matches(want) {
				t.Fatal("unexpected historical material")
			}
			network := protocol.NetworkInstanceID(r.Header.NetworkInstanceID)
			policy := protocol.ImplementedAlgorithms()
			sample.Check(t, protocol.VerifySignature(policy, protocol.ResultSigning, &r.Header, fields.Signature, fields.SignerKeys[1]))
			sample.Check(t, protocol.VerifySignature(policy, protocol.BidSigning, &r.Winner.Bid, fields.Winner.Signature, fields.SignerKeys[0]))
			sample.Check(t, row.Public().VerifyKeyRevealWitnesses(policy, network, fields.KeyRevealWitnesses))
			for _, key := range fields.SignerKeys {
				clear(key.PublicKey)
			}
			for _, side := range fields.KeyRevealWitnesses {
				clear(side.PublicKey)
				clear(side.Proof)
			}
			clear(fields.Signature)
			clear(fields.Winner.Signature)
			clear(r.OriginalInput)
			data, sidecars, e := EncodeSignedRecord(reader, row)
			sample.Check(t, e)
			clear(reader.buffer)
			if !bytes.Equal(data, tc.raw) || !reflect.DeepEqual(sidecars, want.KeyRevealWitnesses) {
				t.Fatal("archive export aliases database")
			}
			clear(data)
			clear(sidecars[0].Proof)
			encoded, e := opened.MarshalSSZ()
			sample.Check(t, e)
			if !bytes.Equal(encoded, tc.raw) {
				t.Fatal("bound record changed")
			}
			if err := StoreNativeReplay(db, opened.Native(), r); err == nil {
				t.Fatal("independent mismatch accepted")
			}
			sample.Check(t, db.Delete(publicKeyKey(network, want.SignerKeys[0].ID(network))))
			if _, err := LoadSignedMaterials(reader, row); !errors.Is(err, ErrSignedRecordUnavailable) {
				t.Fatal("missing role", err)
			}
		})
	}
}

func TestCandidateMaterialTrace(t *testing.T) {
	raw := sample.Input(t, "stored.record", func() []byte {
		return testarchive.Records(t, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")[1]
	})
	traceStoredMaterial(t, "row", raw)
}

func TestCandidateRevealMaterialTrace(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")[2]
	traceStoredMaterial(t, "witness-row", raw)
}

func traceStoredMaterial(t *testing.T, id string, raw []byte) {
	t.Helper()
	db, row, _ := candidateRow(t, raw)
	sample.Begin(id)
	opened, err := LoadSignedMaterials(db, row)
	sample.End()
	sample.Check(t, err)
	data, err := opened.MarshalSSZ()
	sample.Check(t, err)
	if !bytes.Equal(raw, data) {
		t.Fatal("signed wire differs")
	}
	sample.Save(t, id, data)
}

func BenchmarkCandidateMaterials(b *testing.B) {
	raw := testarchive.Records(b, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")[1]
	db, row, r := candidateRow(b, raw)
	f, err := row.RequireNative()
	sample.Check(b, err)
	for _, op := range []string{"wire", "row", "match", "export"} {
		b.Run(op, func(b *testing.B) {
			for b.Loop() {
				switch op {
				case "wire":
					var rec protocol.SignedRecord
					rec, err = protocol.DecodeSignedRecord(raw)
					if err == nil {
						_, err = rec.Open()
					}
				case "row":
					_, err = LoadSignedMaterials(db, row)
				case "match":
					if !f.Matches(r) {
						b.Fatal("record mismatch")
					}
				case "export":
					var data []byte
					data, _, err = EncodeSignedRecord(db, row)
					if !bytes.Equal(raw, data) {
						b.Fatal("wire mismatch")
					}
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
