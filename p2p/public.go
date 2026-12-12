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
	AuctionPublication   = method{"publish-auction", controlLimit, 0, false, false}
	AuctionInventory     = method{"get-active-auction", controlLimit, controlLimit, false, false}
	AuctionObject        = method{"get-auction-object", controlLimit, controlLimit, false, false}
	HeadersByRange       = method{"get-headers-by-range", controlLimit, controlLimit, false, false}
	SubmitTransaction    = method{"submit-transaction", GossipTxLimit, 0, false, false}
	AnnounceTransactions = method{"announce-transactions", controlLimit, 0, false, false}
	TransactionInventory = method{"get-transaction-inventory", controlLimit, controlLimit, false, false}
	TransactionsByHash   = method{"get-transactions-by-hash", controlLimit, TxResponseLimit, false, true}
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
	heights         map[uint64]map[string]headerArrival
	byPeer          map[peer.ID]int
	limit, perPeer  int
	id              func([]byte) string
	publicationAt   time.Time
	publicationDone chan struct{}
}

type headerArrival struct {
	at   time.Time
	from peer.ID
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
	for height, pending := range h.heights {
		if height < head {
			for _, arrival := range pending {
				h.release(arrival.from)
			}
			delete(h.heights, height)
		}
	}
	at := time.Now()
	rpc.Publish = slices.DeleteFunc(rpc.Publish, func(msg *pb.Message) bool {
		if msg.GetTopic() != topic || msg.From != nil || msg.Signature != nil || msg.Seqno != nil || msg.Key != nil {
			return false
		}
		if h.byPeer[from] >= h.perPeer || len(h.heights[head])+len(h.heights[head+1]) >= h.limit {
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
		if h.heights == nil {
			h.heights = make(map[uint64]map[string]headerArrival)
			h.byPeer = make(map[peer.ID]int)
		}
		pending := h.heights[height]
		if pending == nil {
			pending = make(map[string]headerArrival)
			h.heights[height] = pending
		}
		id := h.id(msg.Data)
		if _, ok := pending[id]; !ok {
			pending[id] = headerArrival{at, from}
			h.byPeer[from]++
		}
		return false
	})
}

func (h *headerIngress) release(from peer.ID) {
	h.byPeer[from]--
	if h.byPeer[from] == 0 {
		delete(h.byPeer, from)
	}
}

func (h *headerIngress) gossipReceipt(id string) (time.Time, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, pending := range h.heights {
		if a, ok := pending[id]; ok {
			if h.publicationAt.Before(a.at) {
				return a.at, h.publicationDone
			}
			return a.at, nil
		}
	}
	return time.Time{}, h.publicationDone
}

func (h *headerIngress) validator(local peer.ID, block pubsub.ValidatorEx) pubsub.ValidatorEx {
	return func(ctx context.Context, id peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		if id != local {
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
		result := block(ctx, id, msg)
		if id != local && result != pubsub.ValidationIgnore {
			h.completed(msg.ID)
		}
		return result
	}
}

func (h *headerIngress) completed(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, pending := range h.heights {
		if a, ok := pending[id]; ok {
			h.release(a.from)
			delete(pending, id)
		}
	}
}

func (h *headerIngress) beginPublication() (time.Time, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.publicationAt = time.Now()
	h.publicationDone = make(chan struct{})
	return h.publicationAt, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		close(h.publicationDone)
		h.publicationDone = nil
	}
}

// PublicationReceipt includes earlier Gossip ingress of the identical signed
// bytes, even while its validator is queued. The caller authenticates the
// publication before persisting this observation.
func (m *PublicMesh) PublicationReceipt(height uint64, raw []byte, received time.Time) time.Time {
	if m == nil {
		return received
	}
	h := &m.headers
	h.mu.Lock()
	defer h.mu.Unlock()
	if a, ok := h.heights[height][h.id(raw)]; ok && (received.IsZero() || a.at.Before(received)) {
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
	prefix := h.IDFor(method{name: "public"})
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
	// Keep ingress clocks and digests, never message bodies.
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
	ps, err := pubsub.NewGossipSubWithRouter(ctx, h.Host, router, router.WithDefaultTagTracer(), pubsub.WithAppSpecificRpcInspector(inspect), pubsub.WithNoAuthor(), pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign), pubsub.WithGossipSubProtocols([]protocol.ID{proto}, func(f pubsub.GossipSubFeature, p protocol.ID) bool {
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
		topic, err := ps.Join(name)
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
