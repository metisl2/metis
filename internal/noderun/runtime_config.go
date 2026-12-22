package noderun

import (
	"errors"
	"net"
	"reflect"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/p2p"
	rolesigner "github.com/metisl2/metis/signer"
)

// runtimeConfig is built before opening any node resource. It describes the
// permitted services, not a live lease, a signing decision or sync readiness.
type runtimeConfig struct {
	MemberConfig
	retention              historySettings
	witnessBytes           uint64
	archives               []peer.ID
	gateways               []peer.AddrInfo
	listen, tcpListen      ma.Multiaddr
	announced              []ma.Multiaddr
	exchange               exchangePlan
	rpc, keyReveal, signer bool
	prices                 consensus.PoolBidPrices
}

type exchangePlan struct {
	public, mesh, publishAuctions, discover bool
	seeds                                   []peer.AddrInfo
}

func resolveRuntime(c MemberConfig) (*runtimeConfig, error) {
	r := &runtimeConfig{MemberConfig: c}
	if err := r.resolveRole(); err != nil {
		return nil, err
	}
	if c.AdminPort < 1 || c.AdminPort > 65535 {
		return nil, errors.New("invalid admin port")
	}
	if c.Network == "" || c.Artifacts == "" {
		return nil, errors.New("missing genesis material path")
	}
	var err error
	if r.retention, err = c.retention(); err != nil {
		return nil, err
	}
	if r.archives, err = c.archiveIDs(); err != nil {
		return nil, err
	}
	if r.exchange.seeds, err = peerAddresses(c.Seeds); err != nil {
		return nil, err
	}
	if c.Role == ObserverRole {
		if err := validateBootstrap(r.exchange.seeds); err != nil {
			return nil, err
		}
	}
	r.witnessBytes = c.ReplayWitnessBytes
	if r.witnessBytes == 0 {
		r.witnessBytes = p2p.DefaultReplayWitnessBytes
		if r.retention.Mode == HistoryArchive {
			r.witnessBytes = p2p.ArchiveReplayWitnessBytes
		}
	}
	if r.rpc {
		if reflect.ValueOf(r.RPC).IsZero() {
			r.RPC = DefaultRPCConfig()
		}
		if err := r.RPC.validate(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *runtimeConfig) resolveRole() error {
	if (r.Role == SequencerRole) != (r.OperatorIndex != nil) {
		return errors.New("only sequencers must supply an explicit member index")
	}
	if r.Sequencer.Bid != nil {
		if err := r.Sequencer.Bid.Validate(); err != nil {
			return err
		}
	}
	r.exchange.public = r.Public
	r.exchange.discover = r.Public || r.Role != GatewayRole
	switch r.Role {
	case ObserverRole, GatewayRole:
		if len(r.Gateways) != 0 {
			return errors.New("only a hidden core can configure a Gateways allowlist")
		}
		if !r.Public {
			if r.Role == ObserverRole {
				return errors.New("observer requires public networking")
			}
			c := r.RPC
			if c.HTTP && !net.ParseIP(c.HTTPAddr).IsLoopback() || c.WS && !net.ParseIP(c.WSAddr).IsLoopback() {
				return errors.New("private gateway RPC requires IPC or a loopback IP")
			}
		}
		r.rpc, r.keyReveal = true, r.Role == ObserverRole || !r.Public
		r.exchange.mesh = r.Public
		return r.resolveListeners()
	case ValidatorRole, SequencerRole:
		return r.resolveCore()
	default:
		return errors.New("invalid node runtime role")
	}
}

func (r *runtimeConfig) resolveCore() error {
	if r.Listen != "" || r.Announce != "" || r.TCPListen != "" || r.TCPAnnounce != "" {
		return errors.New("hidden core cannot configure a listener or announce an address")
	}
	gateways, err := peerAddresses(r.Gateways)
	if err != nil {
		return err
	}
	if r.Public && len(gateways) != 2 {
		return errors.New("public core requires two distinct gateways")
	}
	if len(gateways) < 1 || len(gateways) > 2 {
		return errors.New("one or two distinct gateways required")
	}
	r.signer, r.gateways = true, gateways
	if r.Role == ValidatorRole {
		r.exchange.publishAuctions = r.Public
		return nil
	}
	r.rpc, r.keyReveal = true, true
	return r.resolvePrices()
}

func (r *runtimeConfig) resolvePrices() error {
	r.prices = consensus.DefaultPoolBidPrices()
	if r.Sequencer.Bid != nil {
		r.prices = *r.Sequencer.Bid
	}
	updates := r.Sequencer.BidUpdatesGwei
	if uint64(len(updates)) >= rolesigner.MaxProposalChecksPerMember {
		return errors.New("too many bid updates")
	}
	var prior uint64
	for _, amount := range updates {
		if amount <= prior || r.prices.Mode != "fixed" || r.prices.MaxBidGwei != 0 && amount > r.prices.MaxBidGwei {
			return errors.New("bid updates require increasing fixed amounts within the local maximum")
		}
		prior = amount
	}
	return nil
}
