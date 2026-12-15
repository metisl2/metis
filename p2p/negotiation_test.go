package p2p

import (
	"bufio"
	"io"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
)

// Isolate the negotiation cost on a warm connection. Use a small echo for
// both methods so bid execution and chunk encoding do not affect the result.
func BenchmarkStreamNegotiation(b *testing.B) {
	const oneWay = 25 * time.Millisecond
	net := mocknet.New()
	defer func() { _ = net.Close() }()
	client, err := net.GenPeer()
	if err != nil {
		b.Fatal(err)
	}
	server, err := net.GenPeer()
	if err != nil {
		b.Fatal(err)
	}
	h := Host{Host: client}
	for _, m := range []method{Open, Chunk} {
		server.SetStreamHandler(h.IDFor(m), func(s network.Stream) {
			defer func() { _ = s.Close() }()
			data, err := readFrame(bufio.NewReader(s), requestFrame, controlLimit, false)
			if err == nil {
				err = writeFrame(s, responseFrame, data, controlLimit, false)
			}
			if err != nil {
				_ = s.Reset()
				return
			}
			// mocknet flushes buffered frames immediately on Close. Let the
			// link deliver the echo before closing so both legs incur latency.
			_, _ = io.Copy(io.Discard, s)
		})
	}
	net.SetLinkDefaults(mocknet.LinkOptions{Latency: oneWay})
	if _, err = net.LinkPeers(client.ID(), server.ID()); err != nil {
		b.Fatal(err)
	}
	if err = net.ConnectAllButSelf(); err != nil {
		b.Fatal(err)
	}
	c := client.Network().ConnsToPeer(server.ID())[0]
	for _, m := range []method{Open, Chunk} {
		id := h.IDFor(m)
		for _, mode := range []string{"explicit", "known"} {
			b.Run(m.name+"/"+mode, func(b *testing.B) {
				for b.Loop() {
					var err error
					if mode == "known" {
						err = client.Peerstore().AddProtocols(server.ID(), id)
					} else {
						err = client.Peerstore().RemoveProtocols(server.ID(), id)
					}
					if err != nil {
						b.Fatal(err)
					}
					raw, err := c.NewStream(b.Context())
					if err != nil {
						b.Fatal(err)
					}
					s, err := h.negotiate(b.Context(), raw, m)
					if err != nil {
						_ = raw.Reset()
						b.Fatal(err)
					}
					if err = writeFrame(s, requestFrame, []byte{1}, controlLimit, false); err != nil {
						_ = s.Reset()
						b.Fatal(err)
					}
					got, err := readFrame(bufio.NewReader(s), responseFrame, controlLimit, false)
					_ = s.Close()
					if err != nil || len(got) != 1 || got[0] != 1 {
						b.Fatalf("echo %x: %v", got, err)
					}
				}
			})
		}
	}
}
