package p2p

import (
	"context"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/storage"
)

func TestInterleavedArchiveWitnessRelay(t *testing.T) {
	ctx := t.Context()
	first, second, gateway := newTransportPeer(t), newTransportPeer(t), newTransportPeer(t)
	client, other := newTransportPeer(t), newTransportPeer(t)
	connect := func(from, to *Host) {
		t.Helper()
		if err := from.Connect(ctx, peer.AddrInfo{ID: to.ID(), Addrs: to.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}
	connect(client, gateway)
	connect(other, gateway)
	connect(gateway, first)
	connect(gateway, second)
	first.ServeHistory(func(h uint64) (storage.ReplayBundle, error) {
		return storage.ReplayBundle{Witness: []byte{byte(h)}}, nil
	})
	second.ServeHistory(func(h uint64) (storage.ReplayBundle, error) {
		return storage.ReplayBundle{Witness: []byte{byte(h)}, Source: []byte("UPDATE")}, nil
	})
	gateway.ServeArchiveWitnessRelay(ctx, func(uint64) []peer.ID {
		return []peer.ID{first.ID(), second.ID()}
	}, func(context.Context, peer.ID) error { return nil })
	// A busy Gateway serves unrelated heights and other requesters between
	// two attempts. Only the matching manifest should rotate its source.
	for _, item := range []struct {
		client *Host
		height uint64
		source string
	}{{client, 3, ""}, {other, 3, ""}, {client, 4, ""}, {client, 3, "UPDATE"}, {other, 3, "UPDATE"}, {client, 4, "UPDATE"}} {
		data, err := item.client.FetchRelayedBundle(ctx, gateway.ID(), item.height)
		if err != nil || len(data.Witness) != 1 || uint64(data.Witness[0]) != item.height || string(data.Source) != item.source {
			t.Fatalf("relayed H%d from %s: source=%q want=%q err=%v", item.height, item.client.ID(), data.Source, item.source, err)
		}
	}
}
