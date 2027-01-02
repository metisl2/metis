package l1source

import (
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/beacon/params"
	dynssz "github.com/pk910/dynamic-ssz"
)

// Preset is fixed by the trusted network. Archives predating this field used mainnet.
type Preset string

const (
	Mainnet Preset = "mainnet"
	Minimal Preset = "minimal"
)

// Both presets use the same SSZ list bound for historical_roots and
// historical_summaries. The data tree depth excludes the length mix-in.
const (
	HistoricalRootsDepth = 24
	HistoricalRootsLimit = 1 << HistoricalRootsDepth
)

func (p Preset) Valid() bool { return p == "" || p == Mainnet || p == Minimal }
func (p Preset) SlotsPerEpoch() uint64 {
	if p == Minimal {
		return 8
	}
	return params.EpochLength
}
func (p Preset) HistoricalSlots() uint64 {
	if p == Minimal {
		return 64
	}
	return 8192
}
func (p Preset) period(slot uint64) uint64 {
	if p == Minimal {
		return slot / (8 * p.SlotsPerEpoch())
	}
	return slot / params.SyncPeriodLength
}
func (p Preset) committeeSize() int {
	if p == Minimal {
		return 32
	}
	return params.SyncCommitteeSize
}

func (p *Preset) UnmarshalJSON(raw []byte) error {
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return err
	}
	value := Preset(name)
	if value != Mainnet && value != Minimal {
		return errors.New("unknown Beacon preset")
	}
	*p = value
	return nil
}

var mainnetSSZ = dynssz.NewDynSsz(nil)

// Ethereum consensus-specs v1.7.3, presets/minimal/{phase0,altair,gloas}.yaml.
// Keep the preset values used by the dynamic SSZ tags on sync committees,
// Gloas states and signed blocks. Unresolved expressions use mainnet sizes.
var minimalSSZ = dynssz.NewDynSsz(map[string]any{
	"SLOTS_PER_EPOCH":               Minimal.SlotsPerEpoch(),
	"SLOTS_PER_HISTORICAL_ROOT":     Minimal.HistoricalSlots(),
	"SYNC_COMMITTEE_SIZE":           Minimal.committeeSize(),
	"MAX_COMMITTEES_PER_SLOT":       4,
	"EPOCHS_PER_ETH1_VOTING_PERIOD": 4,
	"EPOCHS_PER_HISTORICAL_VECTOR":  64,
	"EPOCHS_PER_SLASHINGS_VECTOR":   64,
	"HISTORICAL_ROOTS_LIMIT":        HistoricalRootsLimit,
	"MIN_SEED_LOOKAHEAD":            1,
	"PTC_SIZE":                      16,
})

// SSZ returns the shared codec for sync committees and Gloas checkpoint data.
func (p Preset) SSZ() *dynssz.DynSsz {
	if p == Minimal {
		return minimalSSZ
	}
	return mainnetSSZ
}
