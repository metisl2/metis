// Package checkpoint authenticates historical execution headers under a registered
// finalized BeaconState. The development chain starts after Capella, so
// historical_summaries[0] covers the first historical window.
package checkpoint

import (
	"encoding/binary"
	"errors"
	"math/bits"

	"github.com/ethereum/go-ethereum/beacon/merkle"
	"github.com/ethereum/go-ethereum/beacon/params"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/l1source"
)

const (
	gloasBlockRoots = 352
	gloasSummaries  = 2950
)

type Anchor struct {
	Preset             l1source.Preset
	Slot               uint64
	StateRoot          common.Hash
	firstExecutionSlot uint64
}

// Opening contains untrusted witnesses. The checkpoint and approved history rules are separate inputs.
type Opening struct {
	Block           l1source.BeaconHeader
	StateBranch     []common.Hash
	ExecutionBranch []common.Hash
	ExecutionRLP    hexutil.Bytes
}

// summaryIndex identifies block_summary_root, the first field of the indexed Summary.
func (a Anchor) summaryIndex(slot uint64) uint64 {
	field := uint64(gloasSummaries)
	return (((field * 2) << l1source.HistoricalRootsDepth) + slot/a.Preset.HistoricalSlots()) * 2
}

func verifyBranch(root common.Hash, index uint64, hashes []common.Hash, leaf common.Hash) error {
	branch := make(merkle.Values, len(hashes))
	for i, node := range hashes {
		branch[i] = merkle.Value(node)
	}
	return merkle.VerifyProof(root, index, branch, merkle.Value(leaf))
}

func (a Anchor) Verify(p Opening) (*types.Header, error) {
	slotsPerRoot := a.Preset.HistoricalSlots()
	vectorDepth := bits.TrailingZeros64(slotsPerRoot)
	slot := p.Block.Slot
	if slot <= a.firstExecutionSlot || slot >= a.Slot || a.Slot/slotsPerRoot > l1source.HistoricalRootsLimit {
		return nil, errors.New("block outside supported checkpoint history")
	}
	field := uint64(gloasBlockRoots)
	if a.Slot-slot > slotsPerRoot {
		field = a.summaryIndex(slot)
		// The vector, Summary container and list's 24-level data tree precede
		// the length sibling. Authenticate the list extent for this post-Capella genesis.
		lengthSibling := vectorDepth + 1 + l1source.HistoricalRootsDepth
		var count common.Hash
		binary.LittleEndian.PutUint64(count[:], a.Slot/slotsPerRoot)
		if len(p.StateBranch) <= lengthSibling || p.StateBranch[lengthSibling] != count {
			return nil, errors.New("historical summary extent differs from checkpoint slot")
		}
	}
	if err := verifyBranch(a.StateRoot, (field<<vectorDepth)+slot%slotsPerRoot, p.StateBranch, p.Block.Hash()); err != nil {
		return nil, err
	}
	var h types.Header
	if err := rlp.DecodeBytes(p.ExecutionRLP, &h); err != nil {
		return nil, err
	}
	if h.BlockAccessListHash == nil || h.SlotNumber == nil || *h.SlotNumber < a.firstExecutionSlot || *h.SlotNumber >= slot {
		return nil, errors.New("invalid Amsterdam execution parent")
	}
	if err := verifyBranch(p.Block.BodyRoot, params.BodyIndexExecBlockHashGloas, p.ExecutionBranch, h.Hash()); err != nil {
		return nil, err
	}
	return &h, nil
}
