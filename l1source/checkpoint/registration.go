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
