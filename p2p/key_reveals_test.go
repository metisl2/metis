package p2p

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

func TestKeyRevealWire(t *testing.T) {
	vector, err := jsonfile.Read[struct {
		P2P struct {
			WireOnlyExample struct{ MetadataSSZ, ResponseSSZ hexutil.Bytes }
		}
	}]("../spec/state/key-reveal.json")
	if err != nil {
		t.Fatal(err)
	}
	item := KeyRevealAnnouncement{Sequence: 0x0102030405060708, KeyID: protocol.Hash{0xaa, 0xbb}, Size: 5279}
	// Independent fixed SSZ layout: LE sequence, exact KeyID, LE byte size.
	want := vector.P2P.WireOnlyExample.MetadataSSZ
	items := []KeyRevealAnnouncement{item}
	raw, err := protocol.MarshalSSZ(&items)
	if err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("metadata SSZ %x: %v", raw, err)
	}
	var decoded []KeyRevealAnnouncement
	if err := Decode(want, &decoded); err != nil || len(decoded) != 1 || decoded[0] != item {
		t.Fatalf("metadata decode %v: %v", decoded, err)
	}
	if err := Decode(append(bytes.Clone(want), 0), &decoded); err == nil {
		t.Fatal("decoded trailing byte")
	}
	if err := checkKeyRevealAnnouncements([]KeyRevealAnnouncement{item, item}, 0, KeyRevealInventoryLimit); err == nil {
		t.Fatal("accepted duplicate metadata")
	}
	if err := checkKeyRevealAnnouncements(items, item.Sequence, KeyRevealInventoryLimit); err == nil {
		t.Fatal("accepted metadata at the inventory cursor")
	}
	item.Size = protocol.MaxKeyRevealBytes + 1
	if err := checkKeyRevealAnnouncements([]KeyRevealAnnouncement{item}, 0, KeyRevealInventoryLimit); err == nil {
		t.Fatal("accepted oversized metadata")
	}
	reveal := protocol.KeyReveal{Sequence: 1, Algorithm: 1, PublicKey: []byte{0xaa, 0xbb}, Proof: []byte{0xcc}}
	// Container offset, one list element offset, then a standalone KeyReveal.
	want = vector.P2P.WireOnlyExample.ResponseSSZ
	raw, err = protocol.MarshalSSZ(&keyRevealResponse{[]protocol.KeyReveal{reveal}})
	if err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("reveal SSZ %x: %v", raw, err)
	}
}

func TestPlanKeyRevealPull(t *testing.T) {
	items := make([]KeyRevealAnnouncement, KeyRevealInventoryLimit)
	for i := range items {
		items[i] = KeyRevealAnnouncement{Sequence: uint64(i + 1), Size: 5279}
	}
	wanted, covered := PlanKeyRevealPull(items, func(item KeyRevealAnnouncement) bool { return item.Sequence != 1 })
	if len(wanted) != KeyRevealPullLimit || wanted[0].Sequence != 2 || covered != KeyRevealPullLimit+1 {
		t.Fatalf("unexpected request %+v from %d covered entries", wanted, covered)
	}
	next, processed := PlanKeyRevealPull(items[covered:], func(KeyRevealAnnouncement) bool { return true })
	if len(next) != KeyRevealPullLimit || processed != KeyRevealPullLimit || next[0].Sequence != wanted[len(wanted)-1].Sequence+1 {
		t.Fatalf("second request skipped or repeated entries: %+v", next)
	}
	wanted, covered = PlanKeyRevealPull(items, func(KeyRevealAnnouncement) bool { return false })
	if len(wanted) != 0 || covered != len(items) {
		t.Fatal("known entries consumed the body budget")
	}
	items[0].Size = protocol.MaxKeyRevealBytes
	items[1].Size = keyRevealResponseBytes - protocol.MaxKeyRevealBytes - 3*keyRevealListOffset
	if n := keyRevealPullCount(items); n != 2 {
		t.Fatalf("exactly fitting pull returned %d entries", n)
	}
	items[1].Size++
	if n := keyRevealPullCount(items); n != 1 {
		t.Fatalf("over-budget pull returned %d entries", n)
	}
}

func TestKeyRevealResponse(t *testing.T) {
	instance := protocol.NetworkInstanceID{1}
	first := protocol.KeyReveal{Sequence: 1, Algorithm: protocol.MLDSA65Algorithm, PublicKey: []byte{1}, Proof: []byte{2}}
	second := first
	second.Sequence = 2
	last := first
	last.Sequence = 4
	keyID := protocol.ConsensusKeyID(instance, first.Algorithm, first.PublicKey)
	const payloadSize = 20 // 18-byte fixed section, one key byte and one proof byte.
	items := []KeyRevealAnnouncement{{1, keyID, payloadSize}, {2, keyID, payloadSize}, {4, keyID, payloadSize}}
	wrongKey := second
	wrongKey.PublicKey = []byte{3}
	wrongSize := second
	wrongSize.Proof = []byte{2, 3}
	unrequested := second
	unrequested.Sequence = 3
	for _, tc := range []struct {
		name    string
		reveals []protocol.KeyReveal
		valid   bool
	}{
		{"empty response", nil, true},
		{"ordered subset", []protocol.KeyReveal{first, last}, true},
		{"descending", []protocol.KeyReveal{last, first}, false},
		{"duplicate", []protocol.KeyReveal{first, first}, false},
		{"unrequested", []protocol.KeyReveal{unrequested}, false},
		{"wrong KeyID", []protocol.KeyReveal{wrongKey}, false},
		{"wrong size", []protocol.KeyReveal{wrongSize}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := (keyRevealResponse{Reveals: tc.reveals}).validate(instance, items); (err == nil) != tc.valid {
				t.Fatalf("unexpected response validation result: %v", err)
			}
		})
	}
}
