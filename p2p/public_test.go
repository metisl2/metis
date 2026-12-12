package p2p

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	native "github.com/metisl2/metis/protocol"
)

func TestPublicHeaderIngressOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mesh := PublicMesh{headers: headerIngress{limit: 1, id: func(raw []byte) string { return string(raw) }}}
		raw := func(sig byte) []byte {
			h := native.SignedHeader{Header: native.ResultHeader{Height: 1}, Signature: []byte{sig}}
			data, err := native.MarshalSSZ(&h)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		topic := publicBlockTopic
		incoming := func(raw []byte, author []byte) {
			rpc := &pubsub.RPC{}
			rpc.Publish = []*pubsubpb.Message{{Topic: &topic, Data: raw, From: author}}
			mesh.headers.observeGossip(t.Context(), topic, rpc, 0)
		}
		stamped := uint64(time.Now().Unix())
		time.Sleep(3 * time.Second)
		first := time.Now()
		incoming(raw(2), []byte("author"))
		incoming(raw(1), nil)
		time.Sleep(time.Second)
		direct, done := mesh.headers.beginPublication()
		if consensus.CheckReceiptTime(stamped, uint64(direct.Unix())) == nil {
			t.Fatal("expected late direct publication")
		}
		receipt := mesh.PublicationReceipt(1, raw(1), direct)
		if !receipt.Equal(first) || consensus.CheckReceiptTime(stamped, uint64(receipt.Unix())) != nil {
			t.Fatal("late publication replaced timely gossip receipt", receipt)
		}
		if other := mesh.PublicationReceipt(1, raw(2), direct); !other.Equal(direct) {
			t.Fatal("a rejected gossip envelope established a publication receipt", other)
		}
		if _, pending := mesh.headers.gossipReceipt(string(raw(1))); pending != nil {
			t.Fatal("earlier gossip waited for later publication")
		}
		done()
		// A local storage failure during overflow leaves the time unknown.
		mesh.headers.retain = func(native.SignedHeader, time.Time) error { return errors.New("receipt store offline") }
		incoming(raw(3), nil)
		if got := mesh.PublicationReceipt(1, raw(1), time.Now()); !got.Equal(first) {
			t.Fatalf("pending receipt replaced: %v", got)
		}
		if got := mesh.PublicationReceipt(1, raw(3), time.Now().Add(time.Second)); !got.IsZero() {
			t.Fatal("discarded receipt became live", got)
		}
		mesh.headers = headerIngress{limit: 1, id: mesh.headers.id}
		// Fill the single asynchronous slot before a healthy, independent
		// direct publication. An invalid overflow must affect only itself.
		checking := make(chan struct{})
		resume := make(chan struct{})
		finished := make(chan struct{})
		mesh.headers.retain = func(h native.SignedHeader, received time.Time) error {
			if h.Signature[0] != 3 || !received.Equal(time.Now()) {
				t.Error("unexpected overflow observation")
			}
			close(checking)
			<-resume
			return nil // the node conclusively rejected this signature
		}
		incoming(raw(1), nil)
		first = time.Now()
		go func() {
			incoming(raw(3), nil)
			close(finished)
		}()
		<-checking
		time.Sleep(time.Millisecond)
		if got := mesh.PublicationReceipt(1, raw(3), time.Now()); !got.Equal(first) {
			t.Fatalf("direct publication lost in-flight overflow receipt: %v", got)
		}
		close(resume)
		<-finished
		mesh.headers.rejected(string(raw(1)))
		direct, done = mesh.headers.beginPublication()
		got := mesh.PublicationReceipt(1, raw(2), direct)
		if !got.Equal(direct) || consensus.CheckReceiptTime(uint64(direct.Unix()), uint64(got.Unix())) != nil {
			t.Fatalf("unrelated gossip suppressed timely publication: %v", got)
		}
		done()
		mesh.headers = headerIngress{limit: 1, id: mesh.headers.id}

		// An early publication must finish authentication before later timely
		// gossip can establish a different receipt or forward this header.
		direct, done = mesh.headers.beginPublication()
		stamped = uint64(direct.Unix()) + 2
		time.Sleep(2 * time.Second)
		incoming(raw(2), nil)
		gossip, pending := mesh.headers.gossipReceipt(string(raw(2)))
		if pending == nil || consensus.CheckReceiptTime(stamped, uint64(gossip.Unix())) != nil {
			t.Fatal("later timely gossip can overtake direct publication")
		}
		select {
		case <-pending:
			t.Fatal("publication released gossip before authentication")
		default:
		}
		if receipt := mesh.PublicationReceipt(1, raw(2), direct); !receipt.Equal(direct) || consensus.CheckReceiptTime(stamped, uint64(receipt.Unix())) == nil {
			t.Fatal("later gossip replaced early publication", receipt)
		}
		done()
		<-pending
	})
}

func TestPublicGossipIdentity(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Active struct {
			Topic, SSZ string
			MessageID  common.Hash
		}
		Instance, TransactionHash, MessageID common.Hash
		Topic, Envelope                      string
	}]("../spec/testvectors/public-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	h := Host{instance: v.Instance}
	m := pubsubpb.Message{Topic: &v.Topic, Data: common.FromHex(v.Envelope)}
	id := common.BytesToHash([]byte(h.gossipID(&m)))
	if id != v.MessageID || id == v.TransactionHash {
		t.Fatal("gossip identity differs", id)
	}
	active := pubsubpb.Message{Topic: &v.Active.Topic, Data: common.FromHex(v.Active.SSZ)}
	if common.BytesToHash([]byte(h.gossipID(&active))) != v.Active.MessageID {
		t.Fatal("auction gossip identity differs")
	}
	v.Topic += "/other"
	if h.gossipID(&m) == string(id[:]) {
		t.Fatal("topic not bound")
	}
}

func TestPublicRoutingAddresses(t *testing.T) {
	ps, err := pstoremem.NewPeerstore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()
	view := publicStore{ps, "/test/public/meshsub"}
	addr := ma.StringCast("/ip4/127.0.0.1/udp/1/quic-v1")
	for _, id := range []peer.ID{"core", "public"} {
		ps.AddAddr(id, addr, time.Hour)
	}
	if err := ps.SetProtocols("public", view.mesh); err != nil {
		t.Fatal(err)
	}
	if len(view.PeerInfo("core").Addrs) != 0 || len(view.PeerInfo("public").Addrs) != 1 {
		t.Fatal("DHT exact-peer address isolation failed")
	}
}

func TestPublicAnnouncedAddress(t *testing.T) {
	key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	advertised := ma.StringCast("/ip4/192.0.2.1/udp/49000/quic-v1")
	h, err := NewPublic(key, consensus.RouteAuthority{}, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"), advertised)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	if addrs := h.Addrs(); len(addrs) != 1 || !addrs[0].Equal(advertised) {
		t.Fatalf("advertised %v", addrs)
	}
}

func TestPublicDualListeners(t *testing.T) {
	key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	quic := ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1")
	tcp := ma.StringCast("/ip4/127.0.0.1/tcp/0")
	tcpAnnounce := ma.StringCast("/dns4/node.example/tcp/49000")
	t.Run("TCP announcement preserves bound QUIC address", func(t *testing.T) {
		h, err := NewHost(key, consensus.RouteAuthority{}, ma.StringCast("/dns4/localhost/udp/0/quic-v1"), ma.StringCast("/ip4/0.0.0.0/tcp/0"), nil, false, tcpAnnounce)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = h.Close() }()
		announced := h.Addrs()
		if len(announced) != 2 || !slices.ContainsFunc(announced, tcpAnnounce.Equal) {
			t.Fatalf("announced %v", announced)
		}
		bound := h.Network().ListenAddresses()
		if len(bound) != 2 {
			t.Fatalf("bound %v", bound)
		}
		for _, addr := range bound {
			if port, err := addr.ValueForProtocol(ma.P_UDP); err == nil {
				if port == "0" || !slices.ContainsFunc(announced, addr.Equal) {
					t.Fatalf("bound QUIC %s, announced %v", addr, announced)
				}
			} else if port, err := addr.ValueForProtocol(ma.P_TCP); err != nil || port == "0" || slices.ContainsFunc(announced, addr.Equal) {
				t.Fatalf("bound TCP %s, announced %v", addr, announced)
			}
		}
	})
	busyTCP, err := manet.Listen(tcp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busyTCP.Close() }()
	busyUDP, err := manet.ListenPacket(ma.StringCast("/ip4/127.0.0.1/udp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busyUDP.Close() }()
	blockedQUIC := busyUDP.LocalMultiaddr().Encapsulate(ma.StringCast("/quic-v1"))
	quicAnnounce := ma.StringCast("/dns4/node.example/udp/49000/quic-v1")
	for _, tc := range []struct {
		name                 string
		quic, tcp, announced ma.Multiaddr
	}{
		{"occupied TCP", quic, busyTCP.Multiaddr(), quicAnnounce},
		{"occupied UDP", blockedQUIC, tcp, tcpAnnounce},
		{"both occupied", blockedQUIC, busyTCP.Multiaddr(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := NewHost(key, consensus.RouteAuthority{}, tc.quic, tc.tcp, nil, false, quicAnnounce, tcpAnnounce)
			if tc.announced == nil {
				if err == nil {
					defer func() { _ = h.Close() }()
					t.Fatalf("started without an available listener and advertised %v", h.Addrs())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = h.Close() }()
			if addrs := h.Addrs(); len(addrs) != 1 || !addrs[0].Equal(tc.announced) {
				t.Fatalf("announced %v, want %s", addrs, tc.announced)
			}
			listeners := h.Network().ListenAddresses()
			if len(listeners) != 1 {
				t.Fatalf("bound %v", listeners)
			}
			client, err := NewPublic(nil, consensus.RouteAuthority{}, quic)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			if err := client.Connect(t.Context(), peer.AddrInfo{ID: h.ID(), Addrs: listeners}); err != nil {
				t.Fatalf("connect to surviving listener %s: %v", listeners[0], err)
			}
		})
	}
}

func TestPublicGossipHasNoAuthor(t *testing.T) {
	key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewPublic(key, consensus.RouteAuthority{}, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	accept := func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
		return pubsub.ValidationAccept
	}
	mesh, err := h.JoinPublic(ctx, nil, accept, accept, accept, func(native.SignedHeader, time.Time) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mesh.Routing.Close() }()
	sub, err := mesh.Transactions.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	if err := mesh.Transactions.Publish(ctx, []byte("tx")); err != nil {
		t.Fatal(err)
	}
	msg, err := sub.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if msg.From != nil || msg.Seqno != nil || msg.Key != nil || msg.Signature != nil {
		t.Fatal("public gossip contains publisher metadata")
	}
}

func TestBusyGatewayGetsLatestAuction(t *testing.T) {
	slow, fast := make(chan pendingAuction, 1), make(chan pendingAuction, 1)
	queues := AuctionPublisher{[]auctionPeerQueue{{pending: slow}, {pending: fast}}}
	for round := range uint64(4) {
		msg := pendingAuction{ref: AuctionRef{Height: 3, Round: round}}
		queues.enqueue(msg)
		if (<-fast).ref != msg.ref {
			t.Fatal("busy gateway delayed available gateway")
		}
	}
	if got := (<-slow).ref.Round; got != 3 {
		t.Fatalf("busy gateway kept round %d", got)
	}
}

func TestPublicPeerScore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	net := mocknet.New()
	defer func() { _ = net.Close() }()
	sender, err := net.GenPeer()
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := net.GenPeer()
	if err != nil {
		t.Fatal(err)
	}
	if err = net.LinkAll(); err != nil {
		t.Fatal(err)
	}
	const prefix = "/test/public"
	name := prefix + "/" + publicTxTopic
	scores := make(chan float64, 1)
	report := func(snapshot map[peer.ID]float64) {
		if score, ok := snapshot[sender.ID()]; ok {
			select {
			case scores <- score:
			default:
			}
		}
	}
	ps, err := pubsub.NewGossipSub(ctx, receiver, publicPeerScore(prefix), pubsub.WithPeerScoreInspect(report, 10*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan byte, 2)
	if err := ps.RegisterTopicValidator(name, func(_ context.Context, _ peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		seen <- msg.Data[0]
		if msg.Data[0] == 0 {
			return pubsub.ValidationIgnore
		}
		return pubsub.ValidationReject
	}); err != nil {
		t.Fatal(err)
	}
	topic, err := ps.Join(name)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := topic.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	out, err := pubsub.NewGossipSub(ctx, sender, pubsub.WithFloodPublish(true))
	if err != nil {
		t.Fatal(err)
	}
	pub, err := out.Join(name)
	if err != nil {
		t.Fatal(err)
	}
	senderSub, err := pub.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer senderSub.Cancel()
	if err := net.ConnectAllButSelf(); err != nil {
		t.Fatal(err)
	}
	for _, value := range []byte{0, 1} {
		if err := pub.Publish(ctx, []byte{value}, pubsub.WithReadiness(pubsub.MinTopicSize(1))); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-seen:
			if got != value {
				t.Fatal(got)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		for {
			select {
			case s := <-scores:
				if value == 0 && s != 0 {
					t.Fatalf("ignored message penalized: %v", s)
				}
				if value == 1 && s == 0 {
					continue
				}
				if value == 1 && (s >= 0 || s < -1) {
					t.Fatalf("invalid message score %v", s)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			break
		}
	}
}
