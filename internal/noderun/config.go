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

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	mafmt "github.com/multiformats/go-multiaddr-fmt"
	manet "github.com/multiformats/go-multiaddr/net"
)

type Config struct {
	SignatureVerifier  string    `json:",omitempty"`
	RPC                RPCConfig `json:",omitzero"`
	History            HistoryConfig
	ReplayWitnessBytes uint64 `json:",omitempty"`
	Listen, Announce   string
	Seeds, Archives    []string
	AdminPort          int
	Network, Artifacts string
	L1References       string `json:",omitempty"`
}

// MemberFile is the saved configuration of a member managed by a network launcher.
type MemberFile struct {
	Config
	Public   bool
	Observer bool
	Gateways []string
	Index    uint64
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
			if err := validateConfigNulls(raw, name+".", []string{"Witness", "CLState", "State", "Logs", "SignatureHistory", "SignatureArchives"}); err != nil {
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

func (c Config) validate() error {
	if _, err := c.retention(); err != nil {
		return err
	}
	if c.AdminPort < 1 || c.AdminPort > 65535 {
		return errors.New("invalid admin port")
	}
	listen, err := ma.NewMultiaddr(c.Listen)
	if err != nil || !quicListenAddress.Matches(listen) {
		return fmt.Errorf("invalid QUIC listen address %q", c.Listen)
	}
	if c.Announce != "" {
		addr, err := ma.NewMultiaddr(c.Announce)
		if err != nil || !dialableQUIC(addr) {
			return fmt.Errorf("invalid QUIC announce address %q", c.Announce)
		}
	}
	for _, addr := range c.Seeds {
		info, err := peer.AddrInfoFromString(addr)
		if err != nil || len(info.Addrs) == 0 {
			return fmt.Errorf("invalid bootstrap address %q", addr)
		}
		transport := info.Addrs[0]
		// A DNSADDR record may resolve to a complete QUIC endpoint.
		if !mafmt.Base(ma.P_DNSADDR).Matches(transport) && !dialableQUIC(transport) {
			return fmt.Errorf("invalid QUIC bootstrap address %q", addr)
		}
	}
	if c.Network == "" || c.Artifacts == "" {
		return errors.New("missing genesis material path")
	}
	return nil
}

var (
	quicAddress       = mafmt.And(mafmt.Or(mafmt.IP, mafmt.Base(ma.P_DNS), mafmt.DNS4, mafmt.DNS6), mafmt.Base(ma.P_UDP), mafmt.Base(ma.P_QUIC_V1))
	quicListenAddress = mafmt.Or(quicAddress, mafmt.And(mafmt.Base(ma.P_IP6ZONE), mafmt.Base(ma.P_IP6), mafmt.Base(ma.P_UDP), mafmt.Base(ma.P_QUIC_V1)))
)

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
