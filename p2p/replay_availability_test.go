package p2p

import (
	"bytes"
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
	check := func(want bool) {
		t.Helper()
		signed, err := view.InstalledRecord(h)
		if (err == nil) != want || want && !bytes.Equal(signed, raw) {
			t.Fatal("reference material", err)
		}
		clear(db.gets)
		page, err := req.page(view)
		if err != nil || page.HasRawSignatures != want || page.Record.Height != h {
			t.Fatal("availability", page, err)
		}
		t.Logf("signed=%t replay=%d sidecar=%d", want, db.gets[string(storage.ReplayKey(h))], db.gets[string(storage.SignatureSidecarKey(h))])
	}
	check(true)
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
	sidecar[0] ^= 1
	if err = db.Put(key, sidecar); err != nil {
		t.Fatal(err)
	}
	check(false)
}
