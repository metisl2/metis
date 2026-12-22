package noderun

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
)

// ConfigReport lists only public settings. Paths, peer identities, reference
// URLs, proof commands and credentials are deliberately absent.
type ConfigReport struct {
	Role                                     Role
	Public                                   bool
	NetworkInstanceID, GenesisBlockID        common.Hash
	SyncMode                                 string
	Listen, TCPListen, Announce, TCPAnnounce string
	AdminPort                                int
	ReplayWitnessBytes                       uint64
	History                                  struct {
		Mode                                                          string
		CLState, State, Witness, Logs, Transactions, SignatureHistory uint64
		DisableLogs                                                   bool
	}
	RPC struct {
		HTTP, WS             []string
		HTTPListen, WSListen string
		IPC, KeyReveal       bool
	}
	Dependencies struct {
		Seeds, Archives, SignatureArchives                                 int
		L1References, SettlementRoute, FinalityEvidence, SignatureVerifier bool
	}
}

// CheckObserver reads the run inputs without claiming the directory, creating
// an identity, opening the node or starting any network service.
func CheckObserver(dir string, requested *Config) (*ConfigReport, error) {
	o, fresh, err := resolveObserver(dir, requested, false)
	if err != nil {
		return nil, err
	}
	if fresh {
		if _, err := os.Stat(dir); err == nil {
			if err := checkObserverDirectory(dir, o.Image, true); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	} else if _, err := os.Lstat(filepath.Join(dir, "genesis")); err == nil {
		// The launcher can save network.json before the first installation.
		// Once installed, check the same CL and EL commitments as startup.
		if err := o.Image.VerifyBase(dir); err != nil {
			return nil, fmt.Errorf("verify installed Genesis offline: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if key, err := networkKey(dir, false); err == nil {
		id, err := peer.IDFromPrivateKey(key)
		if err != nil {
			return nil, err
		}
		if err := validateArchiveSources(o.archives, id); err != nil {
			return nil, err
		}
	} else if !fresh || !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if o.L1References != "" {
		if _, _, err := l1source.ReadReferences(o.L1References); err != nil {
			return nil, err
		}
	}
	if o.retention.SettlementRoute != "" {
		if err := l1sync.ValidateRoute(o.retention.SettlementRoute, o.Image); err != nil {
			return nil, err
		}
	}
	if o.SignatureVerifier != "" {
		if _, _, err := openSignatureVerifier(o.SignatureVerifier); err != nil {
			return nil, err
		}
	}
	return o.report(), nil
}

func (o *Observer) report() *ConfigReport {
	r := &ConfigReport{Role: o.Role, Public: o.Public, NetworkInstanceID: o.Image.NetworkInstanceID(),
		GenesisBlockID: o.Image.Commitments.GenesisBlockID, SyncMode: o.syncMode(),
		Listen: o.Listen, TCPListen: o.TCPListen, Announce: o.Announce, TCPAnnounce: o.TCPAnnounce,
		AdminPort: o.AdminPort, ReplayWitnessBytes: o.witnessBytes}
	h := o.retention
	r.History.Mode, r.History.CLState, r.History.State = h.Mode, h.CLState, h.State
	r.History.Witness, r.History.Logs, r.History.Transactions = h.Witness, h.Logs, h.Transactions
	r.History.SignatureHistory, r.History.DisableLogs = h.SignatureHistory, h.DisableLogs
	r.Dependencies.Seeds, r.Dependencies.Archives, r.Dependencies.SignatureArchives = len(o.exchange.seeds), len(o.archives), len(h.SignatureArchives)
	r.Dependencies.L1References, r.Dependencies.SettlementRoute = o.L1References != "", h.SettlementRoute != ""
	r.Dependencies.FinalityEvidence, r.Dependencies.SignatureVerifier = h.FinalityEvidence != "", o.SignatureVerifier != ""
	c := o.RPC
	if c.HTTP {
		r.RPC.HTTP, r.RPC.HTTPListen = c.HTTPAPI, net.JoinHostPort(c.HTTPAddr, strconv.Itoa(c.HTTPPort))
	}
	if c.WS {
		r.RPC.WS, r.RPC.WSListen = c.WSAPI, net.JoinHostPort(c.WSAddr, strconv.Itoa(c.WSPort))
	}
	r.RPC.IPC = !c.IPCDisable
	r.RPC.KeyReveal = o.keyReveal && (r.RPC.IPC || slices.Contains(r.RPC.HTTP, "metis") || slices.Contains(r.RPC.WS, "metis"))
	return r
}
