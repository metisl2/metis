package execution

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/crypto"
)

const FinalHubRelease = 2
const MaxForkCodeBytes = 32 * 1024

var (
	hubReleaseSlot = common.BytesToHash([]byte{5})
	hubLayoutSlot  = common.BytesToHash([]byte{6})
	oldHubLayoutID = crypto.Keccak256Hash([]byte("METIS_HUB_LAYOUT_BYTES_QUEUE"))
	HubLayoutID    = crypto.Keccak256Hash([]byte("METIS_HUB_LAYOUT_KEY_REVEAL"))
)

func HubLayoutAt(stage uint8) common.Hash {
	if stage == FinalHubRelease {
		return HubLayoutID
	}
	return oldHubLayoutID
}

type HubRelease struct {
	Code []byte
	Hash common.Hash
}
type HubForks struct {
	Heights  [2]uint64
	Releases [3]HubRelease
}

func (f HubForks) Stage(height uint64) uint8 {
	if f.Heights == [2]uint64{} || height >= f.Heights[1] {
		return FinalHubRelease
	}
	if height >= f.Heights[0] {
		return 1
	}
	return 0
}

func (f HubForks) Validate() error {
	if f.Heights == [2]uint64{} {
		return nil
	}
	if f.Heights[0] == 0 || f.Heights[1] <= f.Heights[0] {
		return errors.New("unordered Hub upgrades")
	}
	if len(f.Releases[1].Code)+len(f.Releases[2].Code) > MaxForkCodeBytes {
		return errors.New("hub upgrade combination exceeds code budget")
	}
	return nil
}

type hubState interface {
	GetState(common.Address, common.Hash) common.Hash
	GetCodeHash(common.Address) common.Hash
	SetState(common.Address, common.Hash, common.Hash) common.Hash
	SetCode(common.Address, []byte, tracing.CodeChangeReason) []byte
	Error() error
}

func (f HubForks) apply(db hubState, hub common.Address, parent, height uint64) error {
	stage, target := f.Stage(parent), f.Stage(height)
	for {
		if db.GetState(hub, hubReleaseSlot) != common.BytesToHash([]byte{stage}) {
			return errors.New("hub predecessor release position mismatch")
		}
		if db.GetState(hub, hubLayoutSlot) != HubLayoutAt(stage) {
			return errors.New("hub predecessor layout mismatch")
		}
		if db.GetCodeHash(hub) != f.Releases[stage].Hash {
			return errors.New("hub predecessor code hash mismatch")
		}
		if stage >= target {
			break
		}
		stage++
		r := f.Releases[stage]
		if len(r.Code) == 0 || crypto.Keccak256Hash(r.Code) != r.Hash {
			return errors.New("unapproved Hub successor code")
		}
		db.SetCode(hub, r.Code, tracing.CodeChangeUnspecified)
		db.SetState(hub, hubReleaseSlot, common.BytesToHash([]byte{stage}))
		if stage == FinalHubRelease {
			db.SetState(hub, hubLayoutSlot, HubLayoutID)
		}
		if stage == target {
			break
		}
	}
	return db.Error()
}
