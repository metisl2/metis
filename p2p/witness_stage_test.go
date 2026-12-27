package p2p

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"sync/atomic"
	"testing"

	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/storage"
)

func newTransportPeer(t *testing.T) *Host {
	t.Helper()
	return newNetworkPeer(t, consensus.RouteAuthority{})
}

func newNetworkPeer(t *testing.T, auth consensus.RouteAuthority) *Host {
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

func TestSegmentedReplayTransport(t *testing.T) {
	server, client := newTransportPeer(t), newTransportPeer(t)
	b := storage.ReplayBundle{Record: []byte("signed record"), Source: []byte("source"), Witness: make([]byte, storage.WitnessSegmentBytes+chunkBytes+19)}
	for i := range b.Witness {
		b.Witness[i] = byte(i % 251)
	}
	dir := t.TempDir()
	connect := func(c *Host) {
		if err := c.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}
	connect(client)
	client.ConfigureWitnessStore(dir, uint64(len(b.Witness)-1))
	archive := server.ServeHistory(func(uint64) (storage.ReplayBundle, error) { return b, nil })
	if _, err := client.FetchBundle(t.Context(), server.ID(), 1); err == nil {
		t.Fatal("local replay budget ignored")
	}
	client.ConfigureWitnessStore(dir, uint64(len(b.Witness)))
	var first, damaged atomic.Int32
	server.Handle(Chunk, func(p peer.ID, raw []byte) ([]byte, error) {
		var q ChunkRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		data, err := archive.Chunk(p, raw)
		if q.Part == 1 && q.Position == 0 {
			first.Add(1)
		}
		if q.Part == 1 && q.Position == 3 && damaged.Add(1) == 1 {
			data = bytes.Clone(data)
			data[0] ^= 0xff
		}
		return data, err
	})
	if _, err := client.FetchBundle(t.Context(), server.ID(), 1); !errors.Is(err, ErrInvalidBundle) ||
		err.Error() != ErrInvalidBundle.Error()+": history chunk differs from manifest" {
		t.Fatalf("bad chunk: %v", err)
	}
	// Fresh client recreates the transfer state from its durable prefix.
	restarted := newTransportPeer(t)
	restarted.ConfigureWitnessStore(dir, uint64(len(b.Witness)))
	connect(restarted)
	got, err := restarted.FetchBundle(t.Context(), server.ID(), 1)
	if err != nil || !bytes.Equal(got.Witness, b.Witness) || !bytes.Equal(got.Record, b.Record) || !bytes.Equal(got.Source, b.Source) || first.Load() != 1 {
		t.Fatalf("resumed archive %d, first chunk requests %d, %v", len(got.Witness), first.Load(), err)
	}

	damaged.Store(0)
	if _, err := restarted.FetchBundle(t.Context(), server.ID(), 1); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("expected a staged prefix from the first Archive: %v", err)
	}
	second := newTransportPeer(t)
	secondArchive := second.ServeHistory(func(uint64) (storage.ReplayBundle, error) { return b, nil })
	second.Handle(Chunk, func(p peer.ID, raw []byte) ([]byte, error) {
		var q ChunkRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		if q.Part == 1 && q.Position == 0 {
			return nil, ErrMissingWitness
		}
		return secondArchive.Chunk(p, raw)
	})
	if err := restarted.Connect(t.Context(), peer.AddrInfo{ID: second.ID(), Addrs: second.Addrs()}); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.FetchBundle(t.Context(), second.ID(), 1); err == nil {
		t.Fatal("independent Archive verification reused another Archive's staged bytes")
	}

	gateway := newTransportPeer(t)
	for _, source := range []*Host{server, second} {
		if err := gateway.Connect(t.Context(), peer.AddrInfo{ID: source.ID(), Addrs: source.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}
	gateway.ServeArchiveWitnessRelay(t.Context(), func(uint64) []peer.ID {
		return []peer.ID{second.ID(), server.ID()}
	}, func(context.Context, peer.ID) error { return nil })
	if err := restarted.Connect(t.Context(), peer.AddrInfo{ID: gateway.ID(), Addrs: gateway.Addrs()}); err != nil {
		t.Fatal(err)
	}
	got, err = restarted.FetchRelayedBundle(t.Context(), gateway.ID(), 1, false)
	if err != nil || !bytes.Equal(got.Witness, b.Witness) || !bytes.Equal(got.Record, b.Record) || !bytes.Equal(got.Source, b.Source) {
		t.Fatalf("relayed segmented archive with one incomplete source: %v", err)
	}

	// The primary still advertises the original whole Witness index, but
	// its first page is damaged and the transfer stops after one chunk.
	broken := second.ServeHistoryParts(func(_, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
		out, index, err := b.TransportPart(part)
		if part == 1 {
			out.Witness = bytes.Clone(out.Witness)
			out.Witness[0] ^= 1
		}
		return out, index, err
	})
	var interrupted atomic.Bool
	second.Handle(Chunk, func(p peer.ID, raw []byte) ([]byte, error) {
		var q ChunkRequest
		if err := Decode(raw, &q); err != nil {
			return nil, err
		}
		if q.Part == 1 && q.Position == 1 {
			interrupted.Store(true)
			return nil, ErrMissingWitness
		}
		return broken.Chunk(p, raw)
	})
	if _, err := restarted.FetchRelayedBundle(t.Context(), gateway.ID(), 1, false); err == nil || !interrupted.Load() {
		t.Fatal("expected a transfer failure after the first primary chunk", err)
	}
	before := first.Load()
	got, err = restarted.FetchRelayedBundle(t.Context(), gateway.ID(), 1, true)
	if err != nil || !bytes.Equal(got.Witness, b.Witness) || first.Load() != before+1 {
		t.Fatalf("alternate reused the damaged prefix: first chunk requests %d, %v", first.Load()-before, err)
	}
}
