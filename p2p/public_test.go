package p2p

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
	multistream "github.com/multiformats/go-multistream"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testkeys"
	native "github.com/metisl2/metis/protocol"
)

func TestPublicHeaderIngressOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mesh := PublicMesh{headers: headerIngress{limit: 2, perPeer: 1, id: func(raw []byte) string { return string(raw) }}}
		raw := func(sig byte) []byte {
			h := native.SignedHeader{Header: native.ResultHeader{Height: 1}, Signature: []byte{sig}}
			data, err := native.MarshalSSZ(&h)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		topic := publicBlockTopic
		var admitted *pubsub.Message
		incoming := func(raw []byte, author []byte) bool {
			rpc := &pubsub.RPC{}
			rpc.Publish = []*pubsubpb.Message{{Topic: &topic, Data: raw, From: author}}
			mesh.headers.admit(topic, "sender", rpc, 0)
			if len(rpc.Publish) == 0 {
				return false
			}
			admitted = &pubsub.Message{Message: rpc.Publish[0], ID: mesh.headers.messageID(rpc.Publish[0])}
			return true
		}
		stamped := uint64(time.Now().Unix())
		time.Sleep(3 * time.Second)
		first := time.Now()
		incoming(raw(2), []byte("author"))
		incoming(raw(1), nil)
		time.Sleep(time.Second)
		direct, done := mesh.headers.beginPublication()
		if consensus.CheckReceiptTime(stamped, uint64(direct.Received.Unix())) == nil {
			t.Fatal("expected late direct publication")
		}
		receipt := direct.FirstReceipt(raw(1))
		if !receipt.Equal(first) || consensus.CheckReceiptTime(stamped, uint64(receipt.Unix())) != nil {
			t.Fatal("late publication replaced timely gossip receipt", receipt)
		}
		if other := direct.FirstReceipt(raw(2)); !other.Equal(direct.Received) {
			t.Fatal("a rejected gossip envelope established a publication receipt", other)
		}
		if _, pending := mesh.headers.gossipReceipt(string(raw(1))); pending != nil {
			t.Fatal("earlier gossip waited for later publication")
		}
		done()
		// The sender's slot is occupied before the next envelope is offered.
		if incoming(raw(3), nil) {
			t.Fatal("over-budget envelope reached validation")
		}
		if got := mesh.GossipReceipt(raw(1), time.Now()); !got.Equal(first) {
			t.Fatalf("pending receipt replaced: %v", got)
		}
		// A terminal event for an older envelope with the same ID cannot
		// retire this validation or erase its timestamp.
		tracer := headerReceiptTracer{topic, &mesh.headers}
		stale := &pubsub.Message{Message: &pubsubpb.Message{Topic: &topic, Data: raw(1)}, ID: admitted.ID}
		tracer.DuplicateMessage(stale)
		tracer.RejectMessage(stale, pubsub.RejectValidationThrottled)
		if got := mesh.GossipReceipt(raw(1), time.Now()); !got.Equal(first) || mesh.headers.byPeer["sender"] != 1 {
			t.Fatal("stale terminal callback retired active validation")
		}
		mesh.headers.completed(admitted)
		direct, done = mesh.headers.beginPublication()
		got := direct.FirstReceipt(raw(2))
		if !got.Equal(direct.Received) || consensus.CheckReceiptTime(uint64(direct.Received.Unix()), uint64(got.Unix())) != nil {
			t.Fatalf("unrelated gossip suppressed timely publication: %v", got)
		}
		done()
		mesh.headers = headerIngress{limit: 2, perPeer: 1, id: mesh.headers.id}

		// An early publication must finish authentication before later timely
		// gossip can establish a different receipt or forward this header.
		direct, done = mesh.headers.beginPublication()
		stamped = uint64(direct.Received.Unix()) + 2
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
		if receipt := direct.FirstReceipt(raw(2)); !receipt.Equal(direct.Received) || consensus.CheckReceiptTime(stamped, uint64(receipt.Unix())) == nil {
			t.Fatal("later gossip replaced early publication", receipt)
		}
		done()
		<-pending
	})
}

// Frame completion fixes which volatile observations a direct publication may
// use. Authentication may run before or after the terminal GossipSub callback.
func TestDirectPublicationReceiptAtFrameCompletion(t *testing.T) {
	k, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: k}
	for _, reason := range []string{"offered rejection", "seen duplicate", "validation throttle"} {
		for _, cleanup := range []string{"before frame", "during authentication", "after authentication"} {
			t.Run(reason+"/"+cleanup, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					topic := publicBlockTopic
					mesh := PublicMesh{headers: headerIngress{limit: 1, perPeer: 1, id: func(raw []byte) string { return string(ethcrypto.Keccak256(raw)) }}}
					first := time.Now()
					header := native.SignedHeader{Header: native.ResultHeader{Height: 1, Time: uint64(first.Unix())}}
					digest, err := native.SigningDigest(native.ResultSigning, &header.Header)
					if err != nil {
						t.Fatal(err)
					}
					header.Signature, err = key.SignDigest(t.Context(), common.Hash(digest))
					if err != nil {
						t.Fatal(err)
					}
					raw, err := native.MarshalSSZ(&header)
					if err != nil {
						t.Fatal(err)
					}
					msg := &pubsub.Message{Message: &pubsubpb.Message{Topic: &topic, Data: raw}}
					rpc := &pubsub.RPC{}
					rpc.Publish = []*pubsubpb.Message{msg.Message}
					mesh.headers.admit(topic, "sender", rpc, 0)
					if reason != "offered rejection" {
						msg.ID = mesh.headers.messageID(msg.Message)
					}
					tracer := headerReceiptTracer{topic, &mesh.headers}
					finishGossip := func() {
						switch reason {
						case "offered rejection":
							tracer.RejectMessage(msg, pubsub.RejectBlacklistedSource)
						case "seen duplicate":
							tracer.DuplicateMessage(msg)
						case "validation throttle":
							tracer.RejectMessage(msg, pubsub.RejectValidationThrottled)
						}
						if len(mesh.headers.offered) != 0 || len(mesh.headers.pending) != 0 || len(mesh.headers.byPeer) != 0 {
							t.Fatal("terminal callback retained a public slot")
						}
					}
					time.Sleep(4 * time.Second)
					if cleanup == "before frame" {
						finishGossip()
					}
					direct, done := mesh.headers.beginPublication()
					if cleanup == "during authentication" {
						finishGossip()
					}
					if err := native.VerifySignature(native.SignaturePolicyFor(testkeys.Version), native.ResultSigning, &header.Header, header.Signature, key.PublicKey()); err != nil {
						t.Fatal(err)
					}
					got := direct.FirstReceipt(raw)
					if cleanup == "after authentication" {
						finishGossip()
					}
					done()
					want := first
					if cleanup == "before frame" {
						want = direct.Received
					}
					timely := consensus.CheckReceiptTime(header.Header.Time, uint64(got.Unix())) == nil
					if !got.Equal(want) || timely != (cleanup != "before frame") {
						t.Fatalf("receipt %v timely=%v; want %v", got, timely, want)
					}
					next, end := mesh.headers.beginPublication()
					defer end()
					if got := next.FirstReceipt(raw); !got.Equal(next.Received) {
						t.Fatal("later publication inherited retired receipt", got)
					}
				})
			})
		}
	}
}

func TestPublicGossipIdentity(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Active struct {
			Topic, SSZ string
			MessageID  common.Hash
		}
		Instance, ConsensusGenesis, ExecutionGenesis, TransactionHash, MessageID common.Hash
		Topic, Envelope                                                          string
	}]("../spec/testvectors/public-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	h := Host{instance: v.Instance, consensusGenesis: v.ConsensusGenesis, executionGenesis: v.ExecutionGenesis}
	if v.Topic != string(h.publicPrefix())+"/"+publicTxTopic || v.Active.Topic != string(h.publicPrefix())+"/"+publicAuctionTopic {
		t.Fatal("public topics differ from wire vector")
	}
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
	mesh, err := h.JoinPublic(ctx, nil, accept, accept, accept)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mesh.Routing.Close() }()
	prefix := h.publicPrefix()
	protocols := h.Mux().Protocols()
	for _, id := range []libprotocol.ID{prefix + "/kad/1.0.0", prefix + "/meshsub/1.1.0"} {
		if !slices.Contains(protocols, id) {
			t.Fatalf("missing public protocol %s in %v", id, protocols)
		}
	}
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

// Exercise transport admission on the real GossipSub process loop. A fixed
// application score makes the graylist transition deterministic in mocknet.
func TestPublicHeaderPeerAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	net := mocknet.New()
	defer func() { _ = net.Close() }()
	newPeer := func() host.Host {
		h, err := net.GenPeer()
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	sender, gateway, observer := newPeer(), newPeer(), newPeer()
	if err := net.LinkAll(); err != nil {
		t.Fatal(err)
	}
	const topic = "/test/public/block/1"
	var gray atomic.Bool
	router := pubsub.DefaultGossipSubRouter(gateway)
	mesh := PublicMesh{headers: headerIngress{limit: 2, perPeer: 1, id: func(raw []byte) string { return string(raw) }}}
	dropped := make(chan struct{}, 1)
	opts := []pubsub.Option{
		pubsub.WithNoAuthor(), pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign), pubsub.WithFloodPublish(true),
		pubsub.WithMessageIdFn(func(m *pubsubpb.Message) string { return string(m.Data) }),
	}
	score := pubsub.WithPeerScore(&pubsub.PeerScoreParams{
		AppSpecificWeight: 1, AppSpecificScore: func(id peer.ID) float64 {
			if id == sender.ID() && gray.Load() {
				return -10
			}
			return 0
		}, DecayInterval: pubsub.DefaultDecayInterval, DecayToZero: pubsub.DefaultDecayToZero,
	}, &pubsub.PeerScoreThresholds{GossipThreshold: -1, PublishThreshold: -4, GraylistThreshold: -9})
	inspectHeader := mesh.headers.inspector(topic, router, func() uint64 { return 0 })
	inspect := pubsub.WithAppSpecificRpcInspector(func(from peer.ID, rpc *pubsub.RPC) error {
		count := len(rpc.Publish)
		if err := inspectHeader(from, rpc); err != nil {
			return err
		}
		if count > 0 && from == sender.ID() && gray.Load() && len(rpc.Publish) == 0 {
			select {
			case dropped <- struct{}{}:
			default:
			}
		}
		return nil
	})
	recv, err := pubsub.NewGossipSubWithRouter(ctx, gateway, router, append(slices.Clone(opts), score, inspect, pubsub.WithRawTracer(headerReceiptTracer{topic, &mesh.headers}), router.WithDefaultTagTracer())...)
	if err != nil {
		t.Fatal(err)
	}
	busy, release := make(chan struct{}, 1), make(chan struct{})
	closeValidation := sync.OnceFunc(func() { close(release) })
	defer closeValidation()
	var remoteCalls atomic.Int32
	validate := func(ctx context.Context, id peer.ID, _ *pubsub.Message) pubsub.ValidationResult {
		if id == gateway.ID() {
			return pubsub.ValidationAccept
		}
		remoteCalls.Add(1)
		select {
		case busy <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return pubsub.ValidationReject
	}
	validated := make(chan struct{}, 1)
	wrapped := mesh.headers.validator(gateway.ID(), validate)
	if err := recv.RegisterTopicValidator(topic, func(ctx context.Context, id peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		result := wrapped(ctx, id, msg)
		if id == sender.ID() {
			validated <- struct{}{}
		}
		return result
	}); err != nil {
		t.Fatal(err)
	}
	join := func(ps *pubsub.PubSub) (*pubsub.Topic, *pubsub.Subscription) {
		var options []pubsub.TopicOpt
		if ps == recv {
			options = append(options, pubsub.WithTopicMessageIdFn(mesh.headers.messageID))
		}
		tp, err := ps.Join(topic, options...)
		if err != nil {
			t.Fatal(err)
		}
		sub, err := tp.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Cancel)
		return tp, sub
	}
	mesh.Blocks, _ = join(recv)
	events, err := mesh.Blocks.EventHandler()
	if err != nil {
		t.Fatal(err)
	}
	defer events.Cancel()
	remote := func(h host.Host) (*pubsub.Topic, *pubsub.Subscription) {
		ps, err := pubsub.NewGossipSub(ctx, h, opts...)
		if err != nil {
			t.Fatal(err)
		}
		return join(ps)
	}
	out, _ := remote(sender)
	_, delivered := remote(observer)
	for _, h := range []host.Host{sender, observer} {
		if _, err := net.ConnectPeers(h.ID(), gateway.ID()); err != nil {
			t.Fatal(err)
		}
	}
	for peers := map[peer.ID]bool{}; !peers[sender.ID()] || !peers[observer.ID()]; {
		event, err := events.NextPeerEvent(ctx)
		if err != nil {
			t.Fatal(err)
		}
		peers[event.Peer] = event.Type == pubsub.PeerJoin
	}
	header := native.SignedHeader{Header: native.ResultHeader{Height: 1, Time: uint64(time.Now().Unix())}}
	send := func(signature byte) {
		msg := header
		msg.Signature = []byte{signature}
		raw, err := native.MarshalSSZ(&msg)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.Publish(ctx, raw, pubsub.WithReadiness(pubsub.MinTopicSize(1))); err != nil {
			t.Fatal(err)
		}
	}
	send(1)
	select {
	case <-busy:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	gray.Store(true)
	send(2)
	select {
	case <-dropped:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	private, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	digest, err := native.SigningDigest(native.ResultSigning, &header.Header)
	if err != nil {
		t.Fatal(err)
	}
	header.Signature, err = key.SignDigest(ctx, common.Hash(digest))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := native.MarshalSSZ(&header)
	if err != nil {
		t.Fatal(err)
	}
	first, done := mesh.headers.beginPublication()
	if err := native.VerifySignature(native.SignaturePolicyFor(testkeys.Version), native.ResultSigning, &header.Header, header.Signature, key.PublicKey()); err != nil {
		t.Fatal(err)
	}
	receipt := first.FirstReceipt(raw)
	done()
	if !receipt.Equal(first.Received) || consensus.CheckReceiptTime(header.Header.Time, uint64(receipt.Unix())) != nil {
		t.Fatal("lost timely direct receipt", receipt)
	}
	if err := mesh.PublishHeader(ctx, header); err != nil {
		t.Fatal(err)
	}
	got, err := delivered.Next(ctx)
	if err != nil || !bytes.Equal(got.GetData(), raw) || remoteCalls.Load() != 1 {
		t.Fatal("independent publication delivery", err, remoteCalls.Load())
	}
	closeValidation()
	select {
	case <-validated:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The peer now has a free slot. Only the router's score decision can
	// keep this next envelope out of receipt accounting.
	send(3)
	select {
	case <-dropped:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	mesh.headers.mu.Lock()
	defer mesh.headers.mu.Unlock()
	if mesh.headers.byPeer[sender.ID()] != 0 || remoteCalls.Load() != 1 {
		t.Fatal("graylisted sender charged after its slot was released")
	}
}

func TestPublicMeshSameInstanceDifferentGenesis(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	join := func(auth consensus.RouteAuthority) (*Host, *PublicMesh) {
		h := newNetworkPeer(t, auth)
		accept := func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
			return pubsub.ValidationAccept
		}
		mesh, err := h.JoinPublic(ctx, nil, accept, accept, accept)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mesh.Routing.Close() })
		return h, mesh
	}
	auth := consensus.RouteAuthority{Instance: common.Hash{1}, ConsensusGenesis: common.Hash{2}, ExecutionGenesis: common.Hash{3}}
	a, x := join(auth)
	for _, field := range []string{"CL", "EL"} {
		t.Run(field, func(t *testing.T) {
			other := auth
			if field == "CL" {
				other.ConsensusGenesis[0] ^= 1
			} else {
				other.ExecutionGenesis[0] ^= 1
			}
			b, y := join(other)
			if x.Transactions.String() == y.Transactions.String() || x.Blocks.String() == y.Blocks.String() || x.Auctions.String() == y.Auctions.String() {
				t.Fatal("shared topic across Genesis")
			}
			// Probe the actual public protocols over a compatible connection so the
			// foreign application's Status rejection cannot mask a shared namespace.
			probe := newNetworkPeer(t, other)
			if err := probe.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []libprotocol.ID{a.publicPrefix() + "/kad/1.0.0", a.publicPrefix() + publicMeshProtocol} {
				s, err := probe.NewStream(ctx, b.ID(), id)
				if err == nil {
					_ = s.Reset()
					t.Fatalf("negotiated foreign protocol %s", id)
				}
				if !errors.Is(err, multistream.ErrNotSupported[libprotocol.ID]{}) {
					t.Fatalf("unexpected negotiation failure: %v", err)
				}
			}
		})
	}
}
