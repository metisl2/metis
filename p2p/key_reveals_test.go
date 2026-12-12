package p2p

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

func TestKeyRevealProtocolNegotiation(t *testing.T) {
	auth := consensus.RouteAuthority{Instance: common.Hash{1}, ConsensusGenesis: common.Hash{2}, ExecutionGenesis: common.Hash{3}}
	newPeer := func() *Host {
		t.Helper()
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h, err := NewPublic(key, auth, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h
	}
	server, client := newPeer(), newPeer()
	server.ServeKeyReveals(t.Context(), true, func(protocol.KeyRevealCommitment) []KeyRevealAnnouncement { return nil },
		func([]KeyRevealAnnouncement) []protocol.KeyRevealSidecar { return nil }, func(peer.ID, []KeyRevealAnnouncement) {})
	server.ServePublicKeys(t.Context(), true, func(protocol.KeyRecord) ([]byte, error) { return nil, nil })
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("/metis/%x/%x/%x/dev/1/", auth.Instance[:], auth.ConsensusGenesis[:], auth.ExecutionGenesis[:])
	for _, tc := range []struct {
		method method
		wire   string
	}{
		{AnnounceKeyReveals, "key_reveal/announce"},
		{KeyRevealInventory, "key_reveal/inventory"},
		{KeyRevealsByRequest, "key_reveal/get"},
		{PublicKeysByID, "get-public-keys"},
	} {
		t.Run(tc.wire, func(t *testing.T) {
			want := libprotocol.ID(prefix + tc.wire)
			if got := server.IDFor(tc.method); got != want {
				t.Fatalf("method ID %q, want %q", got, want)
			}
			if tc.method.compressRequest || tc.method.compressResponse || !keyRevealMethod(tc.method) {
				t.Fatal("changed method codec or key-material classification")
			}
			stream, err := client.NewStream(t.Context(), server.ID(), want)
			if err != nil {
				t.Fatal(err)
			}
			_ = stream.Close()
		})
	}
	for _, old := range []string{"announce-key-reveals", "get-key-reveal-inventory", "get-key-reveals"} {
		stream, err := client.NewStream(t.Context(), server.ID(), libprotocol.ID(prefix+old))
		if err == nil {
			_ = stream.Close()
			t.Fatalf("negotiated retired method %q", old)
		}
		if !strings.Contains(err.Error(), "protocols not supported") {
			t.Fatalf("retired method %q failed after negotiation: %v", old, err)
		}
	}
}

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
