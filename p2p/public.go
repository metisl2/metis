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
	mu      sync.Mutex
	heights map[uint64]*heightReceipts
	// The pubsub inspector handles one size-limited RPC at a time. Keep
	// excess entries visible to concurrent direct publication until checked.
	checking        map[string]time.Time
	retain          func(native.SignedHeader, time.Time) error
	limit           int
	id              func([]byte) string
	publicationAt   time.Time
	publicationDone chan struct{}
}

// Only the installed height and its successor are eligible for live admission.
// Once an observation cannot be retained, later copies of an unknown header at
// that height must use history. Already admitted identities remain eligible.
type heightReceipts struct {
	pending map[string]time.Time
	lostAt  time.Time
}

type overflowHeader struct {
	id     string
	header native.SignedHeader
}

func (h *headerIngress) admitGossip(topic string, rpc *pubsub.RPC, head uint64) []overflowHeader {
	h.mu.Lock()
	defer h.mu.Unlock()
	received := time.Now()
	var overflow []overflowHeader
	for height := range h.heights {
		if height < head {
			delete(h.heights, height)
		}
	}
	for _, msg := range rpc.GetPublish() {
		if msg.GetTopic() != topic || msg.From != nil || msg.Signature != nil || msg.Seqno != nil || msg.Key != nil {
			continue
		}
		var header native.SignedHeader
		if err := native.UnmarshalSSZ(&header, msg.Data); err != nil {
			continue
		}
		height := header.Header.Height
		if height == 0 || (height != head && height != head+1) {
			continue
		}
		if h.heights == nil {
			h.heights = make(map[uint64]*heightReceipts)
		}
		b := h.heights[height]
		if b == nil {
			b = &heightReceipts{pending: make(map[string]time.Time)}
			h.heights[height] = b
		}
		id := h.id(msg.Data)
		if _, ok := b.pending[id]; ok || !b.lostAt.IsZero() {
			continue
		}
		if len(b.pending) >= h.limit {
			if _, ok := h.checking[id]; !ok {
				if h.checking == nil {
					h.checking = make(map[string]time.Time)
				}
				h.checking[id] = received
				overflow = append(overflow, overflowHeader{id, header})
			}
			continue
		}
		b.pending[id] = received
	}
	return overflow
}

// Backpressure only this public RPC while the coordinator authenticates excess
// preimages. Direct publication can still read their original arrival times.
func (h *headerIngress) observeGossip(ctx context.Context, topic string, rpc *pubsub.RPC, head uint64) {
	for _, entry := range h.admitGossip(topic, rpc, head) {
		received, prior := h.gossipReceipt(entry.id)
		if prior != nil {
			select {
			case <-prior:
			case <-ctx.Done():
				return
			}
		}
		err := h.retain(entry.header, received)
		h.mu.Lock()
		if err != nil {
			// A local failure prevented authentication or durable retention.
			// Preserve uncertainty for later copies at this height.
			b := h.heights[entry.header.Header.Height]
			if b.lostAt.IsZero() {
				b.lostAt = received
			}
		}
		delete(h.checking, entry.id)
		h.mu.Unlock()
	}
}

func (h *headerIngress) gossipReceipt(id string) (time.Time, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	received := h.checking[id]
	if received.IsZero() {
		for _, b := range h.heights {
			if first, ok := b.pending[id]; ok {
				received = first
				break
			}
		}
	}
	if !received.IsZero() && !h.publicationAt.Before(received) {
		return received, nil
	}
	// An earlier authenticated direct publication can establish the receipt
	// even if this gossip message was not admitted.
	return received, h.publicationDone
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
		if result == pubsub.ValidationReject {
			h.rejected(msg.ID)
		}
		return result
	}
}

func (h *headerIngress) rejected(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, b := range h.heights {
		delete(b.pending, id)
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
	id := h.id(raw)
	if first, ok := h.checking[id]; ok && (received.IsZero() || first.Before(received)) {
		return first
	}
	if b := h.heights[height]; b != nil {
		if first, ok := b.pending[id]; ok {
			if received.IsZero() || first.Before(received) {
				return first
			}
		} else if !b.lostAt.IsZero() && !received.Before(b.lostAt) {
			return time.Time{}
		}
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

func (h *Host) JoinPublic(ctx context.Context, seeds []peer.AddrInfo, tx, block, auction pubsub.ValidatorEx, retainOverflow func(native.SignedHeader, time.Time) error) (*PublicMesh, error) {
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
	const maxPendingReceiptsPerHeight = 512
	blockTopic := string(prefix) + "/" + publicBlockTopic
	mesh := &PublicMesh{Routing: routing, headers: headerIngress{
		retain: retainOverflow, limit: maxPendingReceiptsPerHeight, id: func(raw []byte) string { return h.gossipID(&pb.Message{Topic: &blockTopic, Data: raw}) },
	}}
	inspect := pubsub.WithAppSpecificRpcInspector(func(_ peer.ID, rpc *pubsub.RPC) error {
		h.lock.RLock()
		head := h.authority.Head.H
		h.lock.RUnlock()
		mesh.headers.observeGossip(ctx, blockTopic, rpc, head)
		return nil
	})
	validateBlock := mesh.headers.validator(h.ID(), block)
	ps, err := pubsub.NewGossipSub(ctx, h.Host, inspect, pubsub.WithNoAuthor(), pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign), pubsub.WithGossipSubProtocols([]protocol.ID{proto}, func(f pubsub.GossipSubFeature, p protocol.ID) bool {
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
