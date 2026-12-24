package checkpoint

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

const HistoryV1 protocol.HistoryVersion = 1

// Registration opens the eight-word checkpoint ID. The version in the
// preimage must equal checkpointVersions[id] at the authenticated Registry.
type Registration struct {
	Network, Instance    common.Hash
	HistoryVersion       protocol.HistoryVersion
	Epoch, Slot          uint64
	BlockRoot, StateRoot common.Hash
}

// Rules is scoped to one independently approved Ethereum execution genesis.
// Only a locally approved version selects Beacon layouts. Neither a checkpoint
// preimage nor a proof witness supplies the preset or SSZ layout.
type Rules struct {
	Genesis  common.Hash
	Versions map[protocol.HistoryVersion]l1source.Preset
}

// ApprovedRules installs the production rules for the trusted network.
// Registry upgrades cannot add local support for another HistoryVersion.
func ApprovedRules(auth l1source.Authority) Rules {
	return Rules{Genesis: auth.Genesis, Versions: map[protocol.HistoryVersion]l1source.Preset{
		HistoryV1: auth.Preset,
	}}
}

// RegistrationSlot returns HistoryRegistry's checkpointVersions[id] storage key.
func RegistrationSlot(id common.Hash) common.Hash {
	var mappingSlot common.Hash
	return crypto.Keccak256Hash(id[:], mappingSlot[:])
}

// ID hashes eight static ABI words (256 bytes). Epoch, slot and HistoryVersion
// are big-endian at [96,128), [128,160) and [224,256) with 24, 24 and 28
// leading zero bytes. The Beacon SSZ branch encodes the epoch little-endian.
func (r Registration) ID() (common.Hash, error) {
	if r.HistoryVersion == 0 {
		return common.Hash{}, errors.New("missing Ethereum history version")
	}
	domain := crypto.Keccak256([]byte("METIS_HISTORY_CHECKPOINT_V1"))
	epoch, slot, version := word(r.Epoch), word(r.Slot), word(uint64(r.HistoryVersion))
	return crypto.Keccak256Hash(domain, r.Network[:], r.Instance[:], epoch[:], slot[:],
		r.BlockRoot[:], r.StateRoot[:], version[:]), nil
}

// Anchor takes the ID and version from a trusted registration independently
// of the preimage and selects rules approved for that network and version.
func (r Registration) Anchor(registeredID common.Hash, version protocol.HistoryVersion, rules Rules) (Anchor, error) {
	if version == 0 || version != r.HistoryVersion || rules.Genesis == (common.Hash{}) || r.Network != rules.Genesis {
		return Anchor{}, errors.New("registration differs from approved Ethereum network or authenticated history version")
	}
	preset, ok := rules.Versions[version]
	if !ok || !preset.Valid() {
		return Anchor{}, errors.New("unsupported Ethereum history rules")
	}
	id, err := r.ID()
	if err != nil {
		return Anchor{}, err
	}
	if id != registeredID {
		return Anchor{}, errors.New("checkpoint preimage differs from registered id")
	}
	anchor := Anchor{Preset: preset, Slot: r.Slot, StateRoot: r.StateRoot}
	if r.Network == params.HoodiGenesisHash {
		if preset != l1source.Mainnet || r.Slot <= l1source.HoodiGloasSlot || r.Epoch < l1source.HoodiGloasEpoch {
			return Anchor{}, errors.New("invalid Hoodi Gloas registration")
		}
		anchor.firstExecutionSlot = l1source.HoodiGloasSlot
	}
	return anchor, nil
}

// RegistryRoute is the approved proxy and instance. Its initial implementation
// version does not select the rules for a historical registration.
type RegistryRoute struct {
	Registry                          common.Address
	RegistryCodeHash, HistoryInstance common.Hash
}

type RegistryOpening struct{ Proxy AccountOpening }

// CheckpointVersion reads the uint32 mapping at the authenticated proxy.
// A zero result means that the checkpoint has not been registered.
func (r RegistryRoute) CheckpointVersion(root, id common.Hash, p RegistryOpening) (protocol.HistoryVersion, error) {
	proxy, err := p.Proxy.Open(root, r.Registry)
	if err != nil {
		return 0, err
	}
	if proxy == nil || proxy.CodeHash != r.RegistryCodeHash {
		return 0, errors.New("HistoryRegistry code differs")
	}
	raw, ok := proxy.Words[RegistrationSlot(id)]
	version := binary.BigEndian.Uint32(raw[28:])
	if !ok || raw != word(uint64(version)) {
		return 0, errors.New("missing or noncanonical checkpoint version")
	}
	return protocol.HistoryVersion(version), nil
}

func (r RegistryRoute) Anchor(reg Registration, id common.Hash, version protocol.HistoryVersion, rules Rules) (Anchor, error) {
	if reg.Instance != r.HistoryInstance {
		return Anchor{}, errors.New("registration differs from approved Registry instance")
	}
	return reg.Anchor(id, version, rules)
}
