package p2p

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"testing"

	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestBackgroundAdmission(t *testing.T) {
	for _, tc := range []struct {
		name        string
		method      method
		independent bool
		accepted    int
	}{
		{"connections", SubmitTransaction, true, backgroundConnections},
		{"streams", SubmitTransaction, false, backgroundStreams},
		{"bytes", TransactionsByHash, false, backgroundBytes / (controlLimit + 2*TxResponseLimit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := new(Host)
			var release []func()
			for i := 0; i <= tc.accepted; i++ {
				id := "one"
				if tc.independent {
					id = strconv.Itoa(i)
				}
				done, err := h.admitBackground(id, tc.method)
				if i == tc.accepted {
					if !errors.Is(err, errBackgroundBusy) {
						t.Fatal("excess work admitted")
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					release = append(release, done)
				}
			}
			for _, m := range []method{Open, deliveryStream, register, lookup, Publish, Recover} {
				if done, err := h.admitBackground("core", m); err != nil || done != nil {
					t.Fatal("background budget consumed protected capacity", m.name)
				}
			}
			for _, done := range release {
				done()
			}
			u := h.BackgroundUsage()
			if u.Rejected != 1 || u.Streams != 0 || u.Connections != 0 || u.Bytes != 0 || u.PeakBytes > u.ByteLimit || u.PeakConnections > u.ConnectionLimit || u.PeakStreams > u.StreamLimit {
				t.Fatal(u)
			}
		})
	}
}

// Keep two maximum objects at their first chunk. A third manifest is valid,
// but the receiver must decline it before requesting any chunk.
func TestHistoryAssemblyBudget(t *testing.T) {
	var hosts []*Host
	for range 2 {
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h, err := NewPublic(key, consensus.RouteAuthority{}, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = h.Close() }()
		hosts = append(hosts, h)
	}
	client, server := hosts[0], hosts[1]
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
		t.Fatal(err)
	}
	full, err := server.HistoryObject(make([]byte, historyLimit))
	if err != nil {
		t.Fatal(err)
	}
	small, err := server.HistoryObject([]byte("recovered"))
	if err != nil {
		t.Fatal(err)
	}
	server.Handle(History, func(_ peer.ID, raw []byte) ([]byte, error) {
		var h uint64
		if err := Decode(raw, &h); err != nil {
			return nil, err
		}
		if h == 1 {
			return protocol.MarshalSSZ(&full.Manifest)
		}
		return protocol.MarshalSSZ(&small.Manifest)
	})
	entered := make(chan struct{}, backgroundObjectBytes/historyLimit)
	pending, stop := context.WithCancel(t.Context())
	defer stop()
	server.Handle(Chunk, func(_ peer.ID, raw []byte) ([]byte, error) {
		var req ChunkRequest
		if err := Decode(raw, &req); err != nil {
			return nil, err
		}
		if req.Height == 1 {
			entered <- struct{}{}
			<-pending.Done()
			return nil, pending.Err()
		}
		return small.Chunk(req)
	})
	results := make(chan error, cap(entered))
	for range cap(entered) {
		go func() { _, err := client.FetchHistory(pending, server.ID(), 1); results <- err }()
		select {
		case <-entered:
		case err := <-results:
			t.Fatal("assembly did not reach chunk", err)
		}
	}
	if _, err := client.FetchHistory(pending, server.ID(), 2); !errors.Is(err, errBackgroundBusy) {
		t.Fatal("assembly limit", err)
	}
	u := client.BackgroundUsage()
	if u.ObjectBytes != u.ObjectByteLimit || u.PeakObjectBytes != u.ObjectByteLimit {
		t.Fatal(u)
	}
	stop()
	for range cap(entered) {
		if err := <-results; err == nil {
			t.Fatal("incomplete object accepted")
		}
	}
	raw, err := client.FetchHistory(t.Context(), server.ID(), 2)
	if err != nil || string(raw) != "recovered" || client.BackgroundUsage().ObjectBytes != 0 {
		t.Fatal("assembly capacity not restored", err)
	}
}

func TestHistoryWireLimits(t *testing.T) {
	var h Host
	bundle := storage.ReplayBundle{Record: make([]byte, protocol.MaxRecordBytes), Witness: make([]byte, storage.WitnessSegmentBytes), Source: make([]byte, storage.ReplaySourceLimit)}
	raw, err := protocol.MarshalSSZ(&bundle)
	if err != nil || len(raw) != 24<<20+12 {
		t.Fatal(len(raw), err)
	}
	obj, err := h.HistoryObject(raw)
	if err != nil || len(obj.Manifest.Chunks) != 385 || obj.Manifest.validate(replayBundleType) != nil {
		t.Fatal("inline replay bundle", err)
	}
	signed := storage.SignedReplay{Record: bundle.Record, Source: bundle.Source}
	data, err := protocol.MarshalSSZ(&signed)
	if err != nil || len(data) != 16<<20+8 {
		t.Fatal(len(data), err)
	}
	if _, err := h.historyObject(append(data, 0), signedReplayType); err == nil {
		t.Fatal("signed replay over limit")
	}
	m := HistoryManifest{Content: ContentRef{Kind: replayBundleType, Version: bundleSSZ, Length: 32 << 20}, Chunks: make([]common.Hash, 512)}
	if _, err := protocol.MarshalSSZ(&m); err != nil || m.validate(replayBundleType) != nil {
		t.Fatal("512 chunks", err)
	}
	m.Content.Length++
	if m.validate(replayBundleType) == nil {
		t.Fatal("excess byte with missing chunk")
	}
	m.Chunks = append(m.Chunks, common.Hash{})
	if _, err := protocol.MarshalSSZ(&m); err == nil || m.validate(replayBundleType) == nil {
		t.Fatal("513 chunks")
	}
}
