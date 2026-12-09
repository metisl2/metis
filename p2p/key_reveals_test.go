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
	item := KeyRevealAnnouncement{Reference: protocol.KeyRevealCommitment{Sequence: 0x0102030405060708, Algorithm: 1, KeyID: protocol.Hash{0xaa, 0xbb}, PoPCommitment: protocol.Hash{0xcc}}, Size: 5343}
	// Independent fixed SSZ layout: LE sequence and algorithm, both commitments, LE byte size.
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
	if err := checkKeyRevealAnnouncements([]KeyRevealAnnouncement{item, item}, protocol.KeyRevealCommitment{}, KeyRevealInventoryLimit); err == nil {
		t.Fatal("accepted duplicate metadata")
	}
	if err := checkKeyRevealAnnouncements(items, item.Reference, KeyRevealInventoryLimit); err == nil {
		t.Fatal("accepted metadata at the inventory cursor")
	}
	item.Size = protocol.MaxKeyRevealSidecarBytes + 1
	if err := checkKeyRevealAnnouncements([]KeyRevealAnnouncement{item}, protocol.KeyRevealCommitment{}, KeyRevealInventoryLimit); err == nil {
		t.Fatal("accepted oversized metadata")
	}
	reveal, err := protocol.NewKeyRevealSidecar(protocol.NetworkInstanceID{}, 1, 1, []byte{0xaa, 0xbb}, []byte{0xcc})
	if err != nil {
		t.Fatal(err)
	}
	// Container offset, one list element offset, then a standalone sidecar.
	want = vector.P2P.WireOnlyExample.ResponseSSZ
	raw, err = protocol.MarshalSSZ(&keyRevealResponse{[]protocol.KeyRevealSidecar{reveal}})
	if err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("reveal SSZ %x: %v", raw, err)
	}
}

func TestPlanKeyRevealPull(t *testing.T) {
	items := make([]KeyRevealAnnouncement, KeyRevealInventoryLimit)
	for i := range items {
		items[i] = KeyRevealAnnouncement{Reference: protocol.KeyRevealCommitment{Sequence: uint64(i + 1)}, Size: 5343}
	}
	wanted, covered := PlanKeyRevealPull(items, func(item KeyRevealAnnouncement) bool { return item.Reference.Sequence != 1 })
	if len(wanted) != KeyRevealPullLimit || wanted[0].Reference.Sequence != 2 || covered != KeyRevealPullLimit+1 {
		t.Fatalf("unexpected request %+v from %d covered entries", wanted, covered)
	}
	next, processed := PlanKeyRevealPull(items[covered:], func(KeyRevealAnnouncement) bool { return true })
	if len(next) != KeyRevealPullLimit || processed != KeyRevealPullLimit || next[0].Reference.Sequence != wanted[len(wanted)-1].Reference.Sequence+1 {
		t.Fatalf("second request skipped or repeated entries: %+v", next)
	}
	wanted, covered = PlanKeyRevealPull(items, func(KeyRevealAnnouncement) bool { return false })
	if len(wanted) != 0 || covered != len(items) {
		t.Fatal("known entries consumed the body budget")
	}
	items[0].Size = protocol.MaxKeyRevealSidecarBytes
	items[1].Size = keyRevealResponseBytes - protocol.MaxKeyRevealSidecarBytes - 3*keyRevealListOffset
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
	makeSidecar := func(sequence uint64, proof byte) protocol.KeyRevealSidecar {
		v, err := protocol.NewKeyRevealSidecar(instance, sequence, protocol.MLDSA65Algorithm, []byte{1}, []byte{proof})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	first, second, last := makeSidecar(1, 2), makeSidecar(1, 3), makeSidecar(4, 2)
	if protocol.CompareKeyRevealCommitments(first.Reveal, second.Reveal) > 0 {
		first, second = second, first
	}
	const payloadSize = 84 // 82-byte fixed section, one key byte and one proof byte.
	items := []KeyRevealAnnouncement{{first.Reveal, payloadSize}, {second.Reveal, payloadSize}, {last.Reveal, payloadSize}}
	if err := checkKeyRevealAnnouncements(items, protocol.KeyRevealCommitment{}, KeyRevealPullLimit); err != nil {
		t.Fatalf("distinct PoP commitments for one request: %v", err)
	}
	wrongKey := second
	wrongKey.PublicKey = []byte{3}
	wrongSize := second
	wrongSize.Proof = []byte{2, 3}
	unrequested := second
	unrequested.Reveal.Sequence = 3
	for _, tc := range []struct {
		name    string
		reveals []protocol.KeyRevealSidecar
		valid   bool
	}{
		{"empty response", nil, true},
		{"alternate PoP for the same sequence", []protocol.KeyRevealSidecar{first, second}, true},
		{"ordered subset", []protocol.KeyRevealSidecar{first, last}, true},
		{"descending", []protocol.KeyRevealSidecar{last, first}, false},
		{"duplicate", []protocol.KeyRevealSidecar{first, first}, false},
		{"unrequested", []protocol.KeyRevealSidecar{unrequested}, false},
		{"wrong KeyID", []protocol.KeyRevealSidecar{wrongKey}, false},
		{"wrong size", []protocol.KeyRevealSidecar{wrongSize}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := (keyRevealResponse{Reveals: tc.reveals}).validate(instance, items); (err == nil) != tc.valid {
				t.Fatalf("unexpected response validation result: %v", err)
			}
		})
	}
}
