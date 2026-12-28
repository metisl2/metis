package p2p

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type availabilityReads struct {
	ethdb.Database
	gets map[string]int
}

func (d *availabilityReads) Get(key []byte) ([]byte, error) {
	d.gets[string(key)]++
	return d.Database.Get(key)
}

func TestReplayAvailabilityMaterials(t *testing.T) {
	const fixture = "../spec/testvectors/requests/TestConsecutiveKeyRotations.json"
	img := testgenesis.Approved(t)
	raw := testarchive.Records(t, fixture)[1]
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	db := &availabilityReads{rawdb.NewMemoryDatabase(), make(map[string]int)}
	defer func() { _ = db.Close() }()
	network := protocol.NetworkInstanceID(img.NetworkInstanceID())
	keys := storage.NewPublicKeyStore(db, network)
	for _, key := range r.SignerKeys {
		if err := keys.Put(key.Algorithm, key.ID(network), key.PublicKey); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.StoreNativeReplay(db, f, r); err != nil {
		t.Fatal(err)
	}
	h := r.Header.Height
	view := chainview.NewRecords(protocol.Head{H: h, BlockID: common.Hash{1}}, img, nil, db, common.Hash{}, nil)
	req := AvailabilityRequest{Height: h}
	encoded, err := f.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	wantHash, err := protocol.HashNativeRecord(h, encoded)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		signed, err := view.InstalledRecord(h)
		if (err == nil) != want || want && !bytes.Equal(signed, raw) {
			t.Fatal("reference material", err)
		}
		clear(db.gets)
		page, err := req.page(view)
		if err != nil || page.HasRawSignatures != want || page.Record.Height != h || page.Record.RecordHash != wantHash {
			t.Fatal("availability", page, err)
		}
		if db.gets[string(storage.ReplayKey(h))] != 1 || db.gets[string(storage.SignatureSidecarKey(h))] > 1 {
			t.Fatal("repeated target read", db.gets)
		}
		t.Logf("signed=%t replay=%d sidecar=%d", want, db.gets[string(storage.ReplayKey(h))], db.gets[string(storage.SignatureSidecarKey(h))])
	}
	check(true)
	clear(db.gets)
	if page, err := (AvailabilityRequest{Height: h + 1}).page(view); err != nil || page.Record.Height != 0 || len(db.gets) != 0 {
		t.Fatal("read outside pinned suffix", err, db.gets)
	}
	// Remove one object at a time, using the exact keys written above.
	for _, prefix := range []string{"public-key/", "key-reveal-pop/"} {
		it := db.NewIterator([]byte(prefix), nil)
		if !it.Next() {
			it.Release()
			t.Fatal("missing fixture", prefix)
		}
		key, value := bytes.Clone(it.Key()), bytes.Clone(it.Value())
		it.Release()
		if err = db.Delete(key); err != nil {
			t.Fatal(err)
		}
		check(false)
		if err = db.Put(key, value); err != nil {
			t.Fatal(err)
		}
	}
	key := storage.SignatureSidecarKey(h)
	sidecar, err := db.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Delete(key); err != nil {
		t.Fatal(err)
	}
	check(false)
	publicHash := f.Public().RecordHash()
	i := bytes.Index(sidecar, publicHash[:])
	if i < 0 || bytes.Count(sidecar, publicHash[:]) != 1 {
		t.Fatal("missing or ambiguous public binding")
	}
	sidecar[i] ^= 1
	if err = db.Put(key, sidecar); err != nil {
		t.Fatal(err)
	}
	if _, err := view.InstalledRecord(h); err == nil || !strings.Contains(err.Error(), "signature sidecar differs from replay record") {
		t.Fatal("incorrect public binding", err)
	}
	check(false)
	sidecar[i] ^= 1
	sidecar[0] ^= 1
	if err = db.Put(key, sidecar); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestReplayAvailabilityPenaltyGap(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidTransactionReveal.json")[1]
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.NativeReplay()
	if err != nil || f.Public().Kind() != protocol.InvalidPayload {
		t.Fatal(err)
	}
	h := r.Header.Height
	db := &availabilityReads{rawdb.NewMemoryDatabase(), make(map[string]int)}
	defer func() { _ = db.Close() }()
	if err := storage.StoreNativeReplay(db, f, nil); err != nil {
		t.Fatal(err)
	}
	view := chainview.NewRecords(protocol.Head{H: h, BlockID: common.Hash{1}}, testgenesis.Approved(t), nil, db, common.Hash{}, nil)
	q := AvailabilityRequest{Height: h}
	key := storage.InvalidCandidateKey(h)
	clear(db.gets)
	page, err := q.page(view)
	if err != nil || page.HasRawSignatures || page.Record.Height != h || db.gets[string(storage.ReplayKey(h))] != 1 || db.gets[string(key)] != 1 {
		t.Fatal("unsigned native discovery", page, err, db.gets)
	}
	encoded, err := f.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	want, err := protocol.HashNativeRecord(h, encoded)
	if err != nil || want == protocol.NativeRecordHash(f.Public().RecordHash()) || page.Record.RecordHash != want {
		t.Fatal("discovery must identify the complete penalty", err)
	}
	if err := db.Put(key, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.page(view); err == nil {
		t.Fatal("accepted damaged original")
	}
	if err := db.Delete(key); err != nil {
		t.Fatal(err)
	}
	if _, err := q.page(view); err == nil {
		t.Fatal("accepted unmarked gap")
	}
	if err := db.Put(storage.MissingCandidateKey(h), []byte{1}); err != nil {
		t.Fatal(err)
	}
	clear(db.gets)
	page, err = q.page(view)
	if err != nil || page.FirstReplay != 0 || page.Record.Height != 0 || db.gets[string(storage.ReplayKey(h))] != 0 {
		t.Fatal("served marked gap", page, err, db.gets)
	}
	view = chainview.NewRecords(protocol.Head{H: h + 2, BlockID: common.Hash{2}}, testgenesis.Approved(t), nil, db, common.Hash{}, nil)
	if first, err := view.FirstReplay(h + 2); err != nil || first != h+1 {
		t.Fatal("wrong suffix", first, err)
	}
}
