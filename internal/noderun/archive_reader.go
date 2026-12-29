package noderun

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

// OpenArchivePeers opens outbound-only connections to explicit Archive IDs
// at their configured seed addresses. No discovery, relay fallback, validator,
// transaction pool or local history service runs in this process.
func OpenArchivePeers(ctx context.Context, n *node.Node, dir, config, selected string) (map[string]da.NativeReader, func() error, error) {
	cfg, err := ReadConfig(config, struct {
		Dir string
		MemberFile
	}{}, "Gateways")
	if err != nil {
		return nil, nil, err
	}
	switch cfg.Role {
	case "", ObserverRole, GatewayRole:
	case ValidatorRole, SequencerRole:
		return nil, nil, errors.New("hidden signing nodes cannot connect directly to Archive peers")
	default:
		return nil, nil, fmt.Errorf("unknown node role %q", cfg.Role)
	}
	ids, err := cfg.archiveIDs()
	if err != nil {
		return nil, nil, err
	}
	key, err := networkKey(dir, false)
	if err != nil {
		return nil, nil, err
	}
	local, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := validateArchiveSources(ids, local); err != nil {
		return nil, nil, err
	}
	if selected != "" {
		id, err := peer.Decode(selected)
		if err != nil || !slices.Contains(ids, id) {
			return nil, nil, errors.New("unauthorized Archive PeerID")
		}
		ids = []peer.ID{id}
	} else if len(ids) != 2 {
		return nil, nil, errPruneArchives
	}
	seeds, err := peerAddresses(cfg.Seeds)
	if err != nil {
		return nil, nil, err
	}
	var peers []peer.AddrInfo
	for _, id := range ids {
		i := slices.IndexFunc(seeds, func(p peer.AddrInfo) bool { return p.ID == id })
		if i < 0 {
			return nil, nil, fmt.Errorf("missing fixed Archive seed for %s", id)
		}
		peers = append(peers, seeds[i])
	}
	host, err := p2p.New(key, n.RouteAuthority(), nil, peers)
	if err != nil {
		return nil, nil, err
	}
	readers := map[string]da.NativeReader{}
	for _, source := range peers {
		attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = host.Connect(attempt, source)
		if err == nil {
			_, _, err = host.RemoteProgress(attempt, source.ID)
		}
		cancel()
		if err != nil {
			return nil, nil, errors.Join(archiveUnavailable(ctx, source.ID, err), host.Close())
		}
		readers[source.ID.String()] = nativeReader(host, source.ID)
	}
	return readers, host.Close, nil
}

func nativeReader(host *p2p.Host, id peer.ID) da.NativeReader {
	return func(ctx context.Context, expected protocol.PublicReplay) (*protocol.NativeReplay, error) {
		read, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		h := expected.Header().Height
		root, err := protocol.HashTreeRoot(new(expected.Header()))
		if err != nil {
			return nil, err
		}
		blockID := common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
		page, err := host.HistoryAvailability(read, id, p2p.AvailabilityRequest{Height: h, ViewHeight: h, ViewBlockID: blockID})
		if err != nil {
			// Progress is a diagnostic hint only. Always try the pinned view,
			// since a peer may have advanced since its last announcement.
			if head, path := host.CachedProgress(id); path != "" && head.H < h {
				return nil, fmt.Errorf("native Archive %s advertised H%d below requested H%d: %w", id, head.H, h, err)
			}
			return nil, err
		}
		if page.Record.Height != h || page.Record.Parent != expected.Header().ParentID || page.Record.BlockID != blockID {
			return nil, protocol.ErrMissingCandidate
		}
		full, err := host.FetchReplayRecord(read, id, page.Record)
		if err != nil {
			return nil, err
		}
		if !full.Public().Equal(expected) {
			return nil, errors.New("native Archive differs from frozen public record")
		}
		return full, nil
	}
}
