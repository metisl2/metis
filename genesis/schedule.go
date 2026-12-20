package genesis

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

// NetworkRegistration is the release-approved upgrades.json for one Genesis.
type NetworkRegistration struct {
	NetworkInstanceID, GenesisBlockID common.Hash
	Upgrades                          []protocol.ProtocolUpgrade
}

// UnmarshalJSON enforces the same case-sensitive schema for the embedded
// registry and the independently approved previous release.
func (r *NetworkRegistration) UnmarshalJSON(raw []byte) error {
	type registration NetworkRegistration
	return json.Unmarshal(raw, (*registration)(r), json.RejectUnknownMembers(true))
}

func networkSchedule(networks fs.FS, instance, genesis common.Hash, initial protocol.ProtocolVersion, genesisTime uint64) (protocol.Schedule, bool, error) {
	files, err := fs.Glob(networks, "networks/*/upgrades.json")
	if err != nil {
		return protocol.Schedule{}, false, err
	}
	var selected []protocol.ProtocolUpgrade
	seen := make(map[common.Hash]bool)
	for _, file := range files {
		raw, err := fs.ReadFile(networks, file)
		if err != nil {
			return protocol.Schedule{}, false, err
		}
		var network NetworkRegistration
		if err = json.Unmarshal(raw, &network); err != nil {
			return protocol.Schedule{}, false, err
		}
		if network.NetworkInstanceID == (common.Hash{}) || network.GenesisBlockID == (common.Hash{}) || network.Upgrades == nil {
			return protocol.Schedule{}, false, fmt.Errorf("incomplete network registration %s", file)
		}
		if seen[network.NetworkInstanceID] {
			return protocol.Schedule{}, false, errors.New("duplicate network schedule")
		}
		seen[network.NetworkInstanceID] = true
		if network.NetworkInstanceID != instance {
			// Unselected networks still belong to the same release. Their
			// exact genesis time is checked when selecting that network.
			if _, err := protocol.NewSchedule(protocol.ProtocolV1, 0, network.Upgrades); err != nil {
				return protocol.Schedule{}, false, fmt.Errorf("%s: %w", file, err)
			}
			continue
		}
		if network.GenesisBlockID != genesis {
			return protocol.Schedule{}, false, fmt.Errorf("registered genesis differs for network %s", instance)
		}
		selected = network.Upgrades
	}
	plan, err := protocol.NewSchedule(initial, genesisTime, selected)
	return plan, selected != nil, err
}

// CheckRelease compares the built-in plan with an independently approved
// registration. The Genesis ID commits the initial version. This check is
// separate from startup because nodes may first start after an activation.
func (i *Image) CheckRelease(previous NetworkRegistration, releasedAt uint64) error {
	if !i.registered {
		return errors.New("target network has no built-in protocol registration")
	}
	if previous.NetworkInstanceID != i.NetworkInstanceID() || previous.GenesisBlockID != i.Commitments.GenesisBlockID || previous.Upgrades == nil {
		return errors.New("prior registration missing or for a different genesis")
	}
	prior, err := protocol.NewSchedule(i.manifest.ProtocolVersion, i.Execution.Timestamp, previous.Upgrades)
	if err != nil {
		return err
	}
	return i.Schedule.CheckExtension(prior, releasedAt)
}

// RuntimeChainConfig expands a fresh copy, including every pointer in the
// fork and blob schedules. V1 starts at Amsterdam. Unknown future rules
// are stopped by RequireVersion before opening or executing a block.
func (i *Image) RuntimeChainConfig() *params.ChainConfig {
	config := initialExecutionConfig.chainConfig(i.manifest.ChainID)
	for _, u := range i.Schedule.Upgrades() {
		if i.Schedule.Rules(u.Version).ExecutionFork == forks.Bogota && config.BogotaTime == nil {
			config.BogotaTime = new(u.Timestamp)
		}
	}
	return config
}

// DeploymentSchedule exports exact decimal timestamps even for JS consumers.
type DeploymentSchedule struct {
	InitialProtocolVersion protocol.ProtocolVersion `json:"initialProtocolVersion"`
	Upgrades               []DeploymentUpgrade      `json:"upgrades"`
}
type DeploymentUpgrade struct {
	Timestamp uint64                   `json:"timestamp,string"`
	Version   protocol.ProtocolVersion `json:"version"`
}

func (i *Image) DeploymentSchedule() DeploymentSchedule {
	entries := i.Schedule.Upgrades()
	result := DeploymentSchedule{i.Schedule.InitialVersion(), make([]DeploymentUpgrade, len(entries))}
	for j, u := range entries {
		result.Upgrades[j] = DeploymentUpgrade(u)
	}
	return result
}

// ResolveOrigin authenticates a retained preimage against an existing root.
// It never changes the identity of an inherited projection.
func (i *Image) ResolveOrigin(a l1source.Anchor, root common.Hash) (l1source.Anchor, error) {
	match := func(v protocol.ProtocolVersion) bool {
		a.AuthenticationVersion = common.Hash(i.Schedule.Rules(v).AuthenticationVersion)
		if a.AuthenticationVersion == (common.Hash{}) {
			return false
		}
		actual, err := i.AnchorRoot(a)
		return err == nil && actual == root
	}
	if match(i.Schedule.InitialVersion()) {
		return a, nil
	}
	for _, upgrade := range i.Schedule.Upgrades() {
		if match(upgrade.Version) {
			return a, nil
		}
	}
	return l1source.Anchor{}, errors.New("signed source differs from authenticated history")
}

// UpdateRoot binds a verified successor to the authentication rules of
// this build. Precollection time cannot determine this commitment.
func (i *Image) UpdateRoot(o protocol.BuildContext, child l1source.Anchor) (common.Hash, error) {
	if err := i.Schedule.CheckProduction(o, 0); err != nil {
		return common.Hash{}, err
	}
	child.AuthenticationVersion = common.Hash(i.Schedule.Rules(o.ProtocolVersion).AuthenticationVersion)
	return i.AnchorRoot(child)
}
