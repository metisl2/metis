package noderun

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

const (
	keyRevealPeerTimeout       = time.Second
	keyRevealInventoryInterval = time.Second
)

func (s *service) admitKeyReveal(v protocol.KeyRevealSidecar) error {
	s.mu.Lock()
	added, err := s.node.AdmitKeyRevealSidecar(v)
	s.mu.Unlock()
	if added {
		select {
		case s.keyRevealEvents <- v.Reveal:
		default: // The inventory remains reachable if the announcement queue is full.
		}
	}
	return err
}

func keyRevealAnnouncement(entry node.QueuedKeyReveal) p2p.KeyRevealAnnouncement {
	return p2p.KeyRevealAnnouncement{Reference: entry.Sidecar.Reveal, Size: entry.Size}
}

type announcedKeyReveals struct {
	from  peer.ID
	items []p2p.KeyRevealAnnouncement
}

type keyRevealCursor struct {
	conn  string
	after protocol.KeyRevealCommitment
}

func (s *service) servePublicKeys(ctx context.Context, public bool) {
	s.host.ServePublicKeys(ctx, public, func(ref protocol.KeyRecord) ([]byte, error) {
		return s.node.History().PublicKey(ref)
	})
}

func (s *service) recoverActivePublicKeys(ctx context.Context) {
	view := s.node.History()
	s.recoverPublicKeys(ctx, view, view.MissingActivePublicKeys())
}

func (s *service) recoverReplayPublicKeys(ctx context.Context) {
	view := s.node.History()
	missing, err := view.MissingReplayPublicKeys()
	if err != nil {
		telemetry.Log(ctx, slog.LevelWarn, "enumerate replay public keys", "error", err)
		return
	}
	ticker := time.NewTicker(keyRevealInventoryInterval)
	defer ticker.Stop()
	for len(missing) != 0 && ctx.Err() == nil {
		count := min(len(missing), p2p.MaxPublicKeyLookupItems)
		remaining := s.recoverPublicKeys(ctx, view, missing[:count])
		missing = append(missing[count:], remaining...)
		if len(missing) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *service) recoverPublicKeys(ctx context.Context, view *node.History, missing []protocol.KeyRecord) []protocol.KeyRecord {
	if len(missing) == 0 {
		return nil
	}
	var peers []peer.ID
	for _, gateway := range s.gateways {
		peers = append(peers, gateway.ID)
	}
	for _, id := range s.host.Network().Peers() {
		if !slices.Contains(peers, id) && s.host.PublicKeyPeer(id, s.mesh != nil) {
			peers = append(peers, id)
		}
	}
	for _, id := range peers {
		if len(missing) == 0 || ctx.Err() != nil {
			return missing
		}
		if s.host.Network().Connectedness(id) != network.Connected {
			continue
		}
		for batch := range slices.Chunk(missing, p2p.MaxPublicKeyLookupItems) {
			attempt, cancel := context.WithTimeout(ctx, keyRevealPeerTimeout)
			keys, err := s.host.FetchPublicKeys(attempt, id, batch)
			cancel()
			if err != nil {
				break
			}
			for _, key := range keys {
				_ = view.RetainPublicKey(key.Reference, key.PublicKey)
			}
		}
		missing = slices.DeleteFunc(missing, func(ref protocol.KeyRecord) bool {
			_, err := view.PublicKey(ref)
			return err == nil
		})
	}
	return missing
}

func (s *service) startKeyReveals(ctx context.Context, public bool) {
	s.keyRevealEvents = make(chan protocol.KeyRevealCommitment, p2p.KeyRevealInventoryLimit)
	announcements := make(chan announcedKeyReveals, p2p.KeyRevealInventoryLimit)
	s.host.ServeKeyReveals(ctx, public, func(after protocol.KeyRevealCommitment) []p2p.KeyRevealAnnouncement {
		s.mu.Lock()
		defer s.mu.Unlock()
		entries := s.node.KeyRevealInventory(after, p2p.KeyRevealInventoryLimit)
		items := make([]p2p.KeyRevealAnnouncement, 0, len(entries))
		for _, entry := range entries {
			items = append(items, keyRevealAnnouncement(entry))
		}
		return items
	}, func(items []p2p.KeyRevealAnnouncement) []protocol.KeyRevealSidecar {
		s.mu.Lock()
		defer s.mu.Unlock()
		var reveals []protocol.KeyRevealSidecar
		for _, item := range items {
			if entry, ok := s.node.KeyRevealSidecar(item.Reference); ok && keyRevealAnnouncement(entry) == item {
				reveals = append(reveals, entry.Sidecar)
			}
		}
		return reveals
	}, func(id peer.ID, items []p2p.KeyRevealAnnouncement) {
		select {
		case announcements <- announcedKeyReveals{from: id, items: items}:
		default: // The receiver can recover the hint through inventory.
		}
	})
	s.workers.Go(func() { s.publishKeyReveals(ctx, public) })
	s.workers.Go(func() { s.syncKeyReveals(ctx, public, announcements) })
}

func (s *service) keyRevealPeers(public bool) []peer.ID {
	return slices.DeleteFunc(s.host.Network().Peers(), func(id peer.ID) bool {
		if !s.host.KeyRevealPeer(id, public) {
			return true
		}
		m, err := s.host.Peerstore().FirstSupportedProtocol(id, s.host.IDFor(p2p.KeyRevealInventory))
		return err != nil || m == ""
	})
}

func (s *service) publishKeyReveals(ctx context.Context, public bool) {
	for ctx.Err() == nil {
		var refs []protocol.KeyRevealCommitment
		select {
		case <-ctx.Done():
			return
		case ref := <-s.keyRevealEvents:
			refs = append(refs, ref)
		}
		for range min(len(s.keyRevealEvents), p2p.KeyRevealInventoryLimit-1) {
			refs = append(refs, <-s.keyRevealEvents)
		}
		slices.SortFunc(refs, protocol.CompareKeyRevealCommitments)
		s.mu.Lock()
		var items []p2p.KeyRevealAnnouncement
		for _, ref := range slices.Compact(refs) {
			if entry, ok := s.node.KeyRevealSidecar(ref); ok {
				items = append(items, keyRevealAnnouncement(entry))
			}
		}
		s.mu.Unlock()
		if len(items) == 0 {
			continue
		}
		raw, err := protocol.MarshalSSZ(&items)
		if err != nil {
			continue
		}
		for _, id := range s.keyRevealPeers(public) {
			if ctx.Err() != nil {
				return
			}
			attempt, cancel := context.WithTimeout(network.WithNoDial(ctx, "key reveal announcement"), keyRevealPeerTimeout)
			_, _ = s.host.Call(attempt, id, p2p.AnnounceKeyReveals, raw)
			cancel()
		}
	}
}

func (s *service) syncKeyReveals(ctx context.Context, public bool, announcements <-chan announcedKeyReveals) {
	ticker := time.NewTicker(keyRevealInventoryInterval)
	defer ticker.Stop()
	wake := make(chan struct{}, 1)
	notify := &network.NotifyBundle{ConnectedF: func(network.Network, network.Conn) {
		select {
		case wake <- struct{}{}:
		default:
		}
	}}
	s.host.Network().Notify(notify)
	defer s.host.Network().StopNotify(notify)
	cursors := make(map[peer.ID]keyRevealCursor)
	var last peer.ID
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case ann := <-announcements:
			if s.host.KeyRevealPeer(ann.from, public) {
				s.pullAnnouncedKeyReveals(ctx, ann)
			}
			continue
		case <-ticker.C:
		case <-wake:
		}
		s.recoverActivePublicKeys(ctx)
		last = s.pollKeyRevealInventory(ctx, public, last, cursors)
	}
}

// Poll one peer and advance its cursor by one bounded pull. Cycling through
// the live peers prevents an unavailable source from holding back the others.
func (s *service) pollKeyRevealInventory(ctx context.Context, public bool, last peer.ID, cursors map[peer.ID]keyRevealCursor) peer.ID {
	peers := s.keyRevealPeers(public)
	slices.Sort(peers)
	for id := range cursors {
		if _, ok := slices.BinarySearch(peers, id); !ok {
			delete(cursors, id)
		}
	}
	if len(peers) == 0 {
		return ""
	}
	next, present := slices.BinarySearch(peers, last)
	if present {
		next++
	}
	id := peers[next%len(peers)]
	conns := s.host.Network().ConnsToPeer(id)
	if len(conns) == 0 {
		return id
	}
	conn := conns[0].ID()
	cur := cursors[id]
	if cur.conn != conn {
		cur = keyRevealCursor{conn: conn}
	}
	attempt, cancel := context.WithTimeout(ctx, keyRevealPeerTimeout)
	items, err := s.host.FetchKeyRevealInventory(attempt, id, cur.after)
	cancel()
	if err != nil {
		return id
	}
	cur.after = protocol.KeyRevealCommitment{}
	if len(items) > 0 {
		covered, _ := s.pullKeyReveals(ctx, id, items)
		cur.after = items[covered-1].Reference
	}
	cursors[id] = cur
	return id
}

func (s *service) pullAnnouncedKeyReveals(ctx context.Context, ann announcedKeyReveals) {
	// Budget the entire announcement so a slow source cannot tie up the worker
	// across all its batches. The inventory scan recovers unfinished batches.
	attempt, cancel := context.WithTimeout(ctx, keyRevealPeerTimeout)
	defer cancel()
	for len(ann.items) > 0 && attempt.Err() == nil {
		covered, err := s.pullKeyReveals(attempt, ann.from, ann.items)
		if err != nil {
			return
		}
		ann.items = ann.items[covered:]
	}
}

func (s *service) pullKeyReveals(ctx context.Context, id peer.ID, items []p2p.KeyRevealAnnouncement) (int, error) {
	s.mu.Lock()
	request, covered := p2p.PlanKeyRevealPull(items, func(item p2p.KeyRevealAnnouncement) bool {
		return s.node.WantsKeyReveal(item.Reference)
	})
	s.mu.Unlock()
	if len(request) == 0 {
		return covered, nil
	}
	attempt, cancel := context.WithTimeout(ctx, keyRevealPeerTimeout)
	reveals, err := s.host.FetchKeyReveals(attempt, id, request)
	cancel()
	if err != nil {
		return covered, err
	}
	for _, reveal := range reveals {
		_ = s.admitKeyReveal(reveal)
	}
	return covered, nil
}
