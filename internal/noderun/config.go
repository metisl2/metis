package noderun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/txpool"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	mafmt "github.com/multiformats/go-multiaddr-fmt"
	manet "github.com/multiformats/go-multiaddr/net"
)

type Config struct {
	Sequencer struct {
		Bid            *consensus.PoolBidPrices `json:"bid,omitempty"`
		BidUpdatesGwei []uint64                 `json:"bid_updates_gwei,omitempty"`
	} `json:"sequencer,omitzero"`
	TxPool             txpool.Limits `json:",omitzero"`
	SignatureVerifier  string        `json:",omitempty"`
	RPC                RPCConfig     `json:",omitzero"`
	History            HistoryConfig
	ReplayWitnessBytes uint64 `json:",omitempty"`
	Listen, Announce   string
	TCPListen          string `json:",omitempty"`
	TCPAnnounce        string `json:",omitempty"`
	Seeds, Archives    []string
	AdminPort          int
	Network, Artifacts string
	L1References       string `json:",omitempty"`
}

// MemberFile is the saved configuration of a member managed by a network launcher.
type MemberFile struct {
	Config
	Public   bool
	Role     Role
	Gateways []string
	Index    *uint64 `json:",omitempty"`
}

// ReadConfig decodes the persisted or command-supplied node settings, allowing
// additional nullable lists declared by the caller's configuration schema.
func ReadConfig[T any](path string, defaults T, extraNullable ...string) (T, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- explicit operator-selected node config.
	if err != nil {
		return defaults, err
	}
	return DecodeConfig(data, defaults, extraNullable...)
}

// DecodeConfig overlays the supplied JSON on the selected node's defaults.
func DecodeConfig[T any](data []byte, defaults T, extraNullable ...string) (T, error) {
	cfg := &defaults
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return defaults, err
	}
	if cfg == nil {
		return defaults, errors.New("expected a JSON object")
	}
	var extra json.RawMessage
	err := decoder.Decode(&extra)
	if err == nil {
		return defaults, errors.New("expected a single JSON object")
	}
	if !errors.Is(err, io.EOF) {
		return defaults, err
	}
	return *cfg, validateConfigNulls(data, "", append([]string{"Seeds", "Archives"}, extraNullable...))
}

// The typed decoder already validates member names and types, but treats null as
// a no-op on value fields. Only the config's nullable lists and windows accept it.
func validateConfigNulls(data []byte, prefix string, nullable []string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for name, raw := range fields {
		switch raw[0] {
		case 'n':
			if !slices.ContainsFunc(nullable, func(field string) bool { return strings.EqualFold(name, field) }) {
				return fmt.Errorf("%s%s cannot be null", prefix, name)
			}
		case '{':
			if err := validateConfigNulls(raw, name+".", []string{"HistoryWitness", "Witness", "CLState", "State", "Logs", "SignatureHistory", "SignatureArchives"}); err != nil {
				return err
			}
		case '[':
			var entries []json.RawMessage
			if err := json.Unmarshal(raw, &entries); err != nil {
				return err
			}
			if i := slices.IndexFunc(entries, func(raw json.RawMessage) bool { return string(raw) == "null" }); i >= 0 {
				return fmt.Errorf("%s%s[%d] cannot be null", prefix, name, i)
			}
		}
	}
	return nil
}

func (c *Config) resolvePaths() error {
	paths := []*string{&c.SignatureVerifier, &c.Network, &c.Artifacts, &c.L1References, &c.History.FinalityEvidence, &c.History.SettlementRoute}
	c.History.SignatureArchives = slices.Clone(c.History.SignatureArchives)
	for i := range c.History.SignatureArchives {
		paths = append(paths, &c.History.SignatureArchives[i].Root)
	}
	for _, path := range paths {
		if *path == "" {
			continue
		}
		absolute, err := filepath.Abs(*path)
		if err != nil {
			return err
		}
		*path = absolute
	}
	return nil
}

func validateBootstrap(peers []peer.AddrInfo) error {
	for _, info := range peers {
		for _, transport := range info.Addrs {
			// A DNSADDR record may resolve to a complete QUIC endpoint.
			if !mafmt.Base(ma.P_DNSADDR).Matches(transport) && !dialableQUIC(transport) && !dialableTCP(transport) {
				return fmt.Errorf("invalid bootstrap address %q", transport)
			}
		}
	}
	return nil
}

var (
	tcpAddress        = mafmt.And(mafmt.Or(mafmt.IP, mafmt.Base(ma.P_DNS), mafmt.DNS4, mafmt.DNS6), mafmt.Base(ma.P_TCP))
	tcpListenAddress  = mafmt.Or(tcpAddress, mafmt.And(mafmt.Base(ma.P_IP6ZONE), mafmt.Base(ma.P_IP6), mafmt.Base(ma.P_TCP)))
	quicAddress       = mafmt.And(mafmt.Or(mafmt.IP, mafmt.Base(ma.P_DNS), mafmt.DNS4, mafmt.DNS6), mafmt.Base(ma.P_UDP), mafmt.Base(ma.P_QUIC_V1))
	quicListenAddress = mafmt.Or(quicAddress, mafmt.And(mafmt.Base(ma.P_IP6ZONE), mafmt.Base(ma.P_IP6), mafmt.Base(ma.P_UDP), mafmt.Base(ma.P_QUIC_V1)))
)

func (c *runtimeConfig) resolveListeners() error {
	listen, err := ma.NewMultiaddr(c.Listen)
	if err != nil || !quicListenAddress.Matches(listen) {
		return fmt.Errorf("invalid QUIC listen address %q", c.Listen)
	}
	c.listen = listen
	if c.Announce != "" {
		addr, err := ma.NewMultiaddr(c.Announce)
		if err != nil || !dialableQUIC(addr) {
			return fmt.Errorf("invalid QUIC announce address %q", c.Announce)
		}
		c.announced = append(c.announced, addr)
	}
	if c.TCPListen != "" {
		a, err := ma.NewMultiaddr(c.TCPListen)
		if err != nil || !tcpListenAddress.Matches(a) {
			return fmt.Errorf("invalid TCP fallback listener %q", c.TCPListen)
		}
		c.tcpListen = a
	}
	if c.TCPAnnounce != "" {
		a, err := ma.NewMultiaddr(c.TCPAnnounce)
		if c.TCPListen == "" || err != nil || !dialableTCP(a) {
			return fmt.Errorf("invalid TCP announcement %q", c.TCPAnnounce)
		}
		c.announced = append(c.announced, a)
	}
	return nil
}

func dialableTCP(a ma.Multiaddr) bool {
	port, err := a.ValueForProtocol(ma.P_TCP)
	return err == nil && port != "0" && tcpAddress.Matches(a) && !manet.IsIPUnspecified(a)
}

// Merge transport alternatives without changing the configured relay priority.
func peerAddresses(raw []string) ([]peer.AddrInfo, error) {
	var peers []peer.AddrInfo
	for _, value := range raw {
		info, err := peer.AddrInfoFromString(value)
		if err != nil {
			return nil, err
		}
		if len(info.Addrs) == 0 {
			return nil, errors.New("peer address missing transport")
		}
		i := slices.IndexFunc(peers, func(p peer.AddrInfo) bool { return p.ID == info.ID })
		if i < 0 {
			peers = append(peers, *info)
		} else {
			peers[i].Addrs = append(peers[i].Addrs, info.Addrs...)
		}
	}
	return peers, nil
}

func dialableQUIC(addr ma.Multiaddr) bool {
	if !quicAddress.Matches(addr) || manet.IsIPUnspecified(addr) {
		return false
	}
	port, _ := addr.ValueForProtocol(ma.P_UDP)
	return port != "0"
}

func (c Config) archiveIDs() ([]peer.ID, error) {
	var ids []peer.ID
	for _, raw := range c.Archives {
		id, err := peer.Decode(raw)
		if err != nil || slices.Contains(ids, id) {
			return nil, fmt.Errorf("invalid or duplicate archive identity %q", raw)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func validateArchiveSources(archives []peer.ID, local peer.ID) error {
	if slices.Contains(archives, local) {
		return errors.New("local identity configured as an archive source")
	}
	return nil
}
