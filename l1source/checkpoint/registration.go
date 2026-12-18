package checkpoint

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/l1source"
)

// Registration is the preimage of HistoryRegistry.registered(id).
// The caller supplies the id from the trusted registry and its immutable preset and fork schedule.
type Registration struct {
	Network, Instance, Profile common.Hash
	Epoch, Slot                uint64
	BlockRoot, StateRoot       common.Hash
}

// RegistrationSlot returns HistoryRegistry's registered[id] storage key.
func RegistrationSlot(id common.Hash) common.Hash {
	var mappingSlot common.Hash
	return crypto.Keccak256Hash(id[:], mappingSlot[:])
}

func (r Registration) Anchor(registeredID common.Hash, gloasEpoch uint64, preset l1source.Preset) (Anchor, error) {
	if !preset.Valid() {
		return Anchor{}, errors.New("unsupported Beacon preset")
	}
	domain := crypto.Keccak256([]byte("METIS_HISTORY_CHECKPOINT_V1"))
	var epoch, slot common.Hash
	binary.BigEndian.PutUint64(epoch[24:], r.Epoch)
	binary.BigEndian.PutUint64(slot[24:], r.Slot)
	if crypto.Keccak256Hash(domain, r.Network[:], r.Instance[:], epoch[:], slot[:], r.BlockRoot[:], r.StateRoot[:], r.Profile[:]) != registeredID {
		return Anchor{}, errors.New("checkpoint preimage differs from registered id")
	}
	return Anchor{Preset: preset, Slot: r.Slot, StateRoot: r.StateRoot, GloasEpoch: gloasEpoch}, nil
}

// RegistryRoute comes from the approved deployment, never from the opening.
// The implementation hash binds all five immutable constructor arguments.
type RegistryRoute struct {
	RegistryUpgrade                                                 RegistryUpgrade `json:",omitzero"`
	Registry                                                        common.Address
	RegistryCodeHash                                                common.Hash
	RegistryImplementation                                          common.Address
	RegistryImplementationCodeHash, HistoryInstance, HistoryProfile common.Hash
}

type RegistryUpgrade struct {
	ActivationBlock uint64
	Implementation  common.Address
	CodeHash        common.Hash
}

// At selects by the authenticated Ethereum execution height of the opening,
// independently of the Beacon checkpoint slot or Metis execution height.
func (r RegistryRoute) At(number uint64) RegistryRoute {
	if u := r.RegistryUpgrade; u.ActivationBlock != 0 && number >= u.ActivationBlock {
		r.RegistryImplementation = u.Implementation
		r.RegistryImplementationCodeHash = u.CodeHash
	}
	return r
}

type RegistryOpening struct{ Proxy, Implementation AccountOpening }

func (r RegistryRoute) Verify(root, key common.Hash, p RegistryOpening) (bool, error) {
	proxy, err := p.Proxy.Open(root, r.Registry)
	if err != nil {
		return false, err
	}
	if proxy == nil || proxy.CodeHash != r.RegistryCodeHash {
		return false, errors.New("HistoryRegistry code differs")
	}
	if r.RegistryImplementation == (common.Address{}) || proxy.Words[ImplementationSlot] != common.BytesToHash(r.RegistryImplementation[:]) {
		return false, errors.New("HistoryRegistry implementation slot differs")
	}
	impl, err := p.Implementation.Open(root, r.RegistryImplementation)
	if err != nil {
		return false, err
	}
	if impl == nil || impl.CodeHash != r.RegistryImplementationCodeHash {
		return false, errors.New("HistoryRegistry implementation code differs")
	}
	return proxy.Words[key] == word(1), nil
}

func (r RegistryRoute) Anchor(reg Registration, id common.Hash, auth l1source.Authority) (Anchor, error) {
	if reg.Network != auth.Genesis || reg.Profile != r.HistoryProfile || reg.Instance != r.HistoryInstance {
		return Anchor{}, errors.New("registration differs from approved Ethereum history configuration")
	}
	return reg.Anchor(id, auth.GloasEpoch, auth.Preset)
}
