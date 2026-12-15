package p2p

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/protocol"

	native "github.com/metisl2/metis/protocol"
)

// Development wire limits. Large transaction responses are independently framed.
const (
	GossipTxLimit   = 4 << 10
	TxChunkSize     = chunkBytes
	TxLimit         = 128 << 10 // geth LegacyPool's maximum transaction size
	InventoryLimit  = 64
	TxResponseLimit = TxLimit + 4*InventoryLimit + 4
)

var (
	AuctionPublication   = method{"auction/publish", methodV1, controlLimit, 0, false, false}
	AuctionInventory     = method{"auction/active", methodV1, controlLimit, controlLimit, false, false}
	AuctionObject        = method{"auction/object", methodV1, controlLimit, controlLimit, false, false}
	HeadersByRange       = method{"history/headers-by-range", methodV1, controlLimit, controlLimit, false, false}
	SubmitTransaction    = method{"tx/submit", methodV1, GossipTxLimit, 0, false, false}
	AnnounceTransactions = method{"tx/announce", methodV1, controlLimit, 0, false, false}
	TransactionInventory = method{"tx/inventory", methodV1, controlLimit, controlLimit, false, false}
	TransactionsByHash   = method{"tx/get", methodV1, controlLimit, TxResponseLimit, false, true}
)

type PublicMesh struct {
	headers                        headerIngress
	Routing                        *dht.IpfsDHT
	Transactions, Blocks, Auctions *pubsub.Topic
}

// One complete Validator publication at a time is admitted by the Host. Order
// its ingress with GossipSub before either path starts asynchronous validation.
type headerIngress struct {
	mu              sync.Mutex
	offered         map[string]headerArrival // current RPC only; uncharged until router dispatch
	pending         map[string]headerArrival
	byPeer          map[peer.ID]int
	limit, perPeer  int
	id              func([]byte) string
	publicationAt   time.Time
	publicationDone chan struct{}
}

type headerArrival struct {
	at      time.Time
	from    peer.ID
	message *pb.Message
}

// This hook runs on the GossipSub event loop. Gate the transport envelope
// before decoding any new application header. Only topic validators perform
// signature checks, acquire the coordinator or access durable storage.
func (h *headerIngress) inspector(topic string, router *pubsub.GossipSubRouter, head func() uint64) func(peer.ID, *pubsub.RPC) error {
	return func(from peer.ID, rpc *pubsub.RPC) error {
		if router.AcceptFrom(from) != pubsub.AcceptAll {
			rpc.Publish = nil // preserve subscriptions and control frames
			return nil
		}
		h.admit(topic, from, rpc, head())
		return nil
	}
}

func (h *headerIngress) admit(topic string, from peer.ID, rpc *pubsub.RPC, head uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// A router may discard an entire RPC without any per-message callbacks.
	clear(h.offered)
	at := time.Now()
	rpc.Publish = slices.DeleteFunc(rpc.Publish, func(msg *pb.Message) bool {
		if msg.GetTopic() != topic || msg.From != nil || msg.Signature != nil || msg.Seqno != nil || msg.Key != nil {
			return false
		}
		if h.byPeer[from]+len(h.offered) >= h.perPeer || len(h.pending)+len(h.offered) >= h.limit {
			return true
		}
		var header native.SignedHeader
		if native.UnmarshalSSZ(&header, msg.Data) != nil {
			return false
		}
		height := header.Header.Height
		if height == 0 || (height != head && height != head+1) {
			return false
		}
		if h.offered == nil {
			h.offered = make(map[string]headerArrival)
			h.pending = make(map[string]headerArrival)
			h.byPeer = make(map[peer.ID]int)
		}
		id := h.id(msg.Data)
		if _, ok := h.pending[id]; ok {
			return true
		}
		if _, ok := h.offered[id]; ok {
			return true
		}
		h.offered[id] = headerArrival{at, from, msg}
		return false
	})
}

// GossipSub asks for the topic ID after router admission and envelope checks,
// before deduplication or queueing. Local publishes and older copies may also
// request an ID; only the exact offered envelope owns a validation slot.
func (h *headerIngress) messageID(msg *pb.Message) string {
	id := h.id(msg.Data)
	h.mu.Lock()
	defer h.mu.Unlock()
	if a, ok := h.offered[id]; ok && a.message == msg {
		delete(h.offered, id)
		h.pending[id] = a
		h.byPeer[a.from]++
	}
	return id
}

func (h *headerIngress) gossipReceipt(id string) (time.Time, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if a, ok := h.pending[id]; ok {
		if h.publicationAt.Before(a.at) {
			return a.at, h.publicationDone
		}
		return a.at, nil
	}
	return time.Time{}, h.publicationDone
}

func (h *headerIngress) validator(local peer.ID, block pubsub.ValidatorEx) pubsub.ValidatorEx {
	return func(ctx context.Context, id peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		if id != local {
			// Local publication can win the final delivery dedup race, so an
			// accepted remote validator need not produce a DeliverMessage.
			defer h.completed(msg)
			received, pending := h.gossipReceipt(msg.ID)
			if pending != nil {
				select {
				case <-pending:
				case <-ctx.Done():
					return pubsub.ValidationIgnore
				}
			}
			msg.ValidatorData = received
		}
		return block(ctx, id, msg)
	}
}

// Terminal callbacks can arrive out of order across deliveries of identical
// bytes. A callback may only retire the envelope that acquired the slot.
func (h *headerIngress) completed(msg *pubsub.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := msg.ID
	if id == "" {
		// Some envelope rejections precede message ID assignment.
		if len(h.offered) == 0 {
			return
		}
		id = h.id(msg.Data)
	}
	if a, ok := h.offered[id]; ok && a.message == msg.Message {
		delete(h.offered, id)
	}
	if a, ok := h.pending[id]; ok && a.message == msg.Message {
		delete(h.pending, id)
		h.byPeer[a.from]--
		if h.byPeer[a.from] == 0 {
			delete(h.byPeer, a.from)
		}
	}
}

// PublicationArrival binds one complete direct frame to the Gossip observations
// still eligible at its arrival. It contains only digests and local timestamps.
type PublicationArrival struct {
	Received time.Time
	earlier  map[string]time.Time
	id       func([]byte) string
}

func (p PublicationArrival) FirstReceipt(signedHeader []byte) time.Time {
	if len(p.earlier) > 0 {
		if at, ok := p.earlier[p.id(signedHeader)]; ok {
			return at
		}
	}
	return p.Received
}

func (h *headerIngress) beginPublication() (PublicationArrival, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.publicationAt = time.Now()
	h.publicationDone = make(chan struct{})
	arrival := PublicationArrival{Received: h.publicationAt, id: h.id}
	if count := len(h.offered) + len(h.pending); count > 0 {
		arrival.earlier = make(map[string]time.Time, count)
		for id, offered := range h.offered {
			arrival.earlier[id] = offered.at
		}
		for id, pending := range h.pending {
			arrival.earlier[id] = pending.at
		}
	}
	return arrival, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		close(h.publicationDone)
		h.publicationDone = nil
	}
}

// GossipReceipt includes any earlier live observation of the same signed bytes.
func (m *PublicMesh) GossipReceipt(raw []byte, received time.Time) time.Time {
	if m == nil {
		return received
	}
	h := &m.headers
	h.mu.Lock()
	defer h.mu.Unlock()
	id := h.id(raw)
	a, ok := h.pending[id]
	if !ok {
		a, ok = h.offered[id]
	}
	if ok && (received.IsZero() || a.at.Before(received)) {
		return a.at
	}
	return received
}

// FIND_PEER may return an exact peerstore match even for a non-DHT peer.
// Expose only peers advertising this instance's public mesh protocol.
type publicStore struct {
	peerstore.Peerstore
	mesh protocol.ID
}

func (s publicStore) PeerInfo(id peer.ID) peer.AddrInfo {
	supported, err := s.SupportsProtocols(id, s.mesh)
	if err != nil || len(supported) == 0 {
		return peer.AddrInfo{ID: id}
	}
	return s.Peerstore.PeerInfo(id)
}

type routingHost struct {
	host.Host
	store publicStore
}

func (h routingHost) Peerstore() peerstore.Peerstore { return h.store }

const (
	publicTxTopic      = "tx/1"
	publicBlockTopic   = "block/1"
	publicAuctionTopic = "auction/1"
	publicMeshProtocol = "/meshsub/1.1.0"
)

// Only validator REJECTs contribute to P4. Sparse devnet traffic and
// co-located nodes are expected, so delivery rates and IPs carry no weight.
func publicPeerScore(prefix protocol.ID) pubsub.Option {
	const retention = time.Minute
	topics := make(map[string]*pubsub.TopicScoreParams)
	for _, topic := range []string{publicTxTopic, publicBlockTopic, publicAuctionTopic} {
		topics[string(prefix)+"/"+topic] = &pubsub.TopicScoreParams{
			TopicWeight: 1, TimeInMeshQuantum: time.Second,
			InvalidMessageDeliveriesWeight: -1, InvalidMessageDeliveriesDecay: pubsub.ScoreParameterDecay(retention),
		}
	}
	return pubsub.WithPeerScore(&pubsub.PeerScoreParams{
		AppSpecificScore: func(peer.ID) float64 { return 0 }, Topics: topics, RetainScore: retention,
		DecayInterval: pubsub.DefaultDecayInterval, DecayToZero: pubsub.DefaultDecayToZero,
	}, &pubsub.PeerScoreThresholds{GossipThreshold: -1, PublishThreshold: -4, GraylistThreshold: -9})
}

func (h *Host) JoinPublic(ctx context.Context, seeds []peer.AddrInfo, tx, block, auction pubsub.ValidatorEx) (*PublicMesh, error) {
	prefix := h.publicPrefix()
	proto := prefix + publicMeshProtocol
	routing, err := dht.New(routingHost{h.Host, publicStore{h.Peerstore(), proto}}, dht.ProtocolPrefix(prefix), dht.Mode(dht.ModeServer), dht.DisableValues(), dht.DisableProviders(), dht.BootstrapPeers(seeds...))
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = routing.Close()
		}
	}()
	// Bound in-flight block validation globally and per forwarding peer.
	const maxPendingReceipts = 1024
	const maxPendingReceiptsPerPeer = 32
	blockTopic := string(prefix) + "/" + publicBlockTopic
	mesh := &PublicMesh{Routing: routing, headers: headerIngress{
		limit: maxPendingReceipts, perPeer: maxPendingReceiptsPerPeer, id: func(raw []byte) string { return h.gossipID(&pb.Message{Topic: &blockTopic, Data: raw}) },
	}}
	router := pubsub.DefaultGossipSubRouter(h.Host)
	inspect := mesh.headers.inspector(blockTopic, router, func() uint64 {
		h.lock.RLock()
		defer h.lock.RUnlock()
		return h.authority.Head.H
	})
	validateBlock := mesh.headers.validator(h.ID(), block)
	ps, err := pubsub.NewGossipSubWithRouter(ctx, h.Host, router, router.WithDefaultTagTracer(), pubsub.WithRawTracer(headerReceiptTracer{blockTopic, &mesh.headers}), pubsub.WithAppSpecificRpcInspector(inspect), pubsub.WithNoAuthor(), pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign), pubsub.WithGossipSubProtocols([]protocol.ID{proto}, func(f pubsub.GossipSubFeature, p protocol.ID) bool {
		return p == proto && pubsub.GossipSubDefaultFeatures(f, pubsub.GossipSubID_v11)
	}), pubsub.WithMessageIdFn(h.gossipID), pubsub.WithMaxMessageSize(controlLimit), publicPeerScore(prefix))
	if err != nil {
		return nil, err
	}
	for _, t := range []struct {
		name      string
		validator pubsub.ValidatorEx
		dest      **pubsub.Topic
	}{{publicTxTopic, tx, &mesh.Transactions}, {publicBlockTopic, validateBlock, &mesh.Blocks}, {publicAuctionTopic, auction, &mesh.Auctions}} {
		name := string(prefix) + "/" + t.name
		if err = ps.RegisterTopicValidator(name, h.observeGossip(t.name, t.validator), pubsub.WithValidatorConcurrency(4)); err != nil {
			return nil, err
		}
		var opts []pubsub.TopicOpt
		if t.name == publicBlockTopic {
			opts = append(opts, pubsub.WithTopicMessageIdFn(mesh.headers.messageID))
		}
		topic, err := ps.Join(name, opts...)
		if err != nil {
			return nil, err
		}
		sub, err := topic.Subscribe()
		if err != nil {
			return nil, err
		}
		*t.dest = topic
		go func() {
			defer sub.Cancel()
			for {
				if _, err := sub.Next(ctx); err != nil {
					return
				}
			}
		}()
	}
	if err = routing.Bootstrap(ctx); err != nil {
		return nil, err
	}
	success = true
	return mesh, nil
}

func (h *Host) observeGossip(topic string, validate pubsub.ValidatorEx) pubsub.ValidatorEx {
	return func(ctx context.Context, id peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		result := validate(ctx, id, msg)
		if n := h.metrics.Load(); n != nil {
			decision := "ignore"
			switch result {
			case pubsub.ValidationAccept:
				decision = "accept"
			case pubsub.ValidationReject:
				decision = "reject"
			}
			n.Gossip.WithLabelValues(topic, decision).Inc()
		}
		return result
	}
}

func (h *Host) gossipID(m *pb.Message) string {
	var domain [32]byte
	copy(domain[:], "METIS_GOSSIP_MESSAGE")
	topic := m.GetTopic()
	size := binary.LittleEndian.AppendUint32(nil, uint32(len(topic))) // #nosec G115 -- protobuf message and topic bounded by controlLimit
	return string(crypto.Keccak256(domain[:], h.instance[:], size, []byte(topic), m.Data))
}

const ArchiveLookupTimeout = 2 * time.Second

func (m *PublicMesh) ConnectArchive(ctx context.Context, h *Host, id peer.ID) error {
	if len(h.Network().ConnsToPeer(id)) != 0 {
		return nil
	}
	if m == nil {
		return errors.New("archive peer is disconnected and public routing is disabled")
	}
	return m.ConnectRoutedPeer(ctx, h, id)
}

func (m *PublicMesh) ConnectRoutedPeer(ctx context.Context, h *Host, id peer.ID) error {
	ctx, cancel := context.WithTimeout(ctx, ArchiveLookupTimeout)
	defer cancel()
	info, err := m.Routing.FindPeer(ctx, id)
	if err != nil {
		return err
	}
	return h.Connect(ctx, info)
}

// Inventory peers include connected request handlers and peers in the public routing table.
func (m *PublicMesh) InventoryPeers(h *Host) []peer.ID {
	var sources []peer.ID
	for _, id := range h.Network().Peers() {
		proto, err := h.Peerstore().FirstSupportedProtocol(id, h.IDFor(TransactionInventory))
		if err == nil && proto != "" {
			sources = append(sources, id)
		}
	}
	for _, id := range m.Routing.RoutingTable().ListPeers() {
		if !slices.Contains(sources, id) {
			sources = append(sources, id)
		}
	}
	return sources
}
