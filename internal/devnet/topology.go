package devnet

import (
	"crypto/mldsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/noderun"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/protocol"
)

var (
	coreMembers   = []string{"relay-a", "relay-b", "validator", "sequencer-a", "sequencer-b"}
	publicMembers = slices.Concat(coreMembers, []string{"archive", "archive-b", "full"})
)

const DevelopmentNetwork = "spec/genesis"

// Standalone observers select their own Genesis source. Devnet orchestration
// supplies the source for the whole network and may rewrite member configs.
func readDevnetConfig(path string, starting bool) (noderun.MemberFile, error) {
	read := jsonfile.Read[noderun.MemberFile]
	if starting {
		read = func(path string) (noderun.MemberFile, error) {
			return noderun.ReadConfig(path, noderun.MemberFile{RPC: noderun.DefaultRPCConfig()}, "Gateways")
		}
	}
	cfg, err := read(path)
	if err == nil && cfg.Network != "" {
		return noderun.MemberFile{}, fmt.Errorf("standalone node configuration in %s; use metis-node run --datadir %q", path, filepath.Dir(path))
	}
	return cfg, err
}

func InitNetwork(root string, base int, public bool, gatewayCount int) error {
	if gatewayCount < 1 || gatewayCount > 2 || public && gatewayCount != 2 {
		return errors.New("use one or two gateways on a private network and two on a public network")
	}
	members := coreMembers
	if public {
		members = publicMembers
	}
	if base < 1 || base > 65536-2-len(publicMembers)-len(members) {
		return errors.New("invalid loopback port range")
	}
	for _, name := range publicMembers {
		path := filepath.Join(root, name, "network.json")
		existing, err := readDevnetConfig(path, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if existing.Public != public {
			return fmt.Errorf("devnet mode differs from existing configuration in %s", path)
		}
	}
	var topology networkTopology
	for i, name := range coreMembers[:gatewayCount] {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		id, err := noderun.EnsurePeerIdentity(dir)
		if err != nil {
			return err
		}
		topology.gateways = append(topology.gateways, fmt.Sprintf("/ip4/127.0.0.1/udp/%d/quic-v1/p2p/%s", base+i, id))
	}
	for i, name := range members {
		if i == 1 && gatewayCount == 1 {
			continue
		}
		if err := topology.initMember(filepath.Join(root, name), name, i, base, public); err != nil {
			return err
		}
	}
	return nil
}

func developmentOperator(dir string, role noderun.Role, fixtureSeed byte) error {
	path := filepath.Join(dir, noderun.OperatorConfigFile)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	op, err := crypto.ToECDSA(common.LeftPadBytes([]byte{fixtureSeed}, 32))
	if err != nil {
		return err
	}
	native, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), crypto.FromECDSA(op))
	if err != nil {
		return err
	}
	cfg := noderun.OperatorConfig{Algorithm: protocol.MLDSA65Algorithm, PublicKey: native.PublicKey().Bytes(), KeyFile: "operator.key", PasswordFile: "operator.password"}
	if role == noderun.ValidatorRole {
		// Keep repeated updates within the local bridge and CI wait budgets.
		cfg.L1AnchorMinPublishInterval = "5s"
	}
	passwordPath := filepath.Join(dir, cfg.PasswordFile)
	password, err := signing.ReadPasswordFile(passwordPath)
	if errors.Is(err, os.ErrNotExist) {
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return err
		}
		password = hex.AppendEncode(nil, secret[:])
		clear(secret[:])
		err = os.WriteFile(passwordPath, password, 0600)
	}
	if err != nil {
		return err
	}
	defer clear(password)
	if err = keystore.Save(filepath.Join(dir, cfg.KeyFile), native, password, keystore.LightKDFParams()); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

type networkTopology struct {
	gateways []string
	archives []string
}

func (t *networkTopology) initMember(dir, name string, i, base int, public bool) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	id, err := noderun.EnsurePeerIdentity(dir)
	if err != nil {
		return err
	}
	c := noderun.MemberFile{Public: public, AdminPort: base + 2 + i, RPC: noderun.DefaultRPCConfig()}
	c.RPC.HTTP = i != 2
	c.RPC.HTTPAddr = "127.0.0.1"
	c.RPC.HTTPPort = c.AdminPort + len(publicMembers)
	if c.RPC.HTTP {
		c.RPC.HTTPAPI = append(c.RPC.HTTPAPI, "metis")
	}
	if name == "full" {
		c.RPC.HTTPAPI = append(c.RPC.HTTPAPI, "txpool")
	}
	if name == "full" || name == "archive" {
		c.RPC.HTTPAPI = append(c.RPC.HTTPAPI, "debug")
	}
	c.RPC.IPCDisable = true
	switch {
	case i < 2:
		c.Role = noderun.GatewayRole
		c.Listen = fmt.Sprintf("/ip4/127.0.0.1/udp/%d/quic-v1", base+i)
		if len(t.gateways) == 2 {
			c.Seeds = []string{t.gateways[1-i]}
		}
	case i >= len(coreMembers):
		c.Role = noderun.ObserverRole
		c.History.Mode = noderun.HistoryArchive
		c.Seeds = t.gateways
		c.Listen = "/ip4/127.0.0.1/udp/0/quic-v1"
		if name != "full" {
			t.archives = append(t.archives, id.String())
		} else {
			c.History.Mode = noderun.HistoryFull
			c.Archives = t.archives
		}
	default:
		c.Gateways = t.gateways
		// Fixture key seeds are independent of the permanent index.
		var fixtureSeed byte
		switch name {
		case "validator":
			c.Role, fixtureSeed = noderun.ValidatorRole, 1
		case "sequencer-a":
			c.Role, c.Index, fixtureSeed = noderun.SequencerRole, new(uint64(0)), 2
		case "sequencer-b":
			c.Role, c.Index, fixtureSeed = noderun.SequencerRole, new(uint64(1)), 3
		default:
			return fmt.Errorf("unknown development operator %q", name)
		}
		if err := developmentOperator(dir, c.Role, fixtureSeed); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "network.json"), raw, 0600)
}
