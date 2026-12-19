package checkpoint

import (
	"errors"
	"fmt"
	"math/bits"

	"github.com/attestantio/go-eth2-client/spec/electra"
	"github.com/attestantio/go-eth2-client/spec/fulu"
	"github.com/attestantio/go-eth2-client/spec/gloas"
	beacon "github.com/ethereum/go-ethereum/beacon/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/pk910/dynamic-ssz/treeproof"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func (a Anchor) stateTree(raw []byte, slot uint64) (*treeproof.Node, error) {
	d, err := a.Preset.SSZ()
	if err != nil {
		return nil, err
	}
	if a.gloas(slot) {
		var s gloas.BeaconState
		if err := d.UnmarshalSSZ(&s, raw); err != nil {
			return nil, err
		}
		if uint64(s.Slot) != slot {
			return nil, errors.New("wrong Gloas state slot")
		}
		return d.GetTree(&s)
	}
	var s fulu.BeaconState
	if err := d.UnmarshalSSZ(&s, raw); err != nil {
		return nil, err
	}
	if uint64(s.Slot) != slot {
		return nil, errors.New("wrong Fulu state slot")
	}
	return d.GetTree(&s)
}

func branch(t *treeproof.Node, i uint64) ([]common.Hash, error) {
	p, err := t.Prove(int(i)) // #nosec G115 -- fixed SSZ paths fit a 64-bit index.
	if err != nil {
		return nil, err
	}
	b := make([]common.Hash, len(p.Hashes))
	for j, v := range p.Hashes {
		b[j] = common.BytesToHash(v)
	}
	return b, nil
}

func (a Anchor) blockTree(raw []byte, slot uint64) (beacon.Header, *treeproof.Node, error) {
	var h beacon.Header
	d, err := a.Preset.SSZ()
	if err != nil {
		return h, nil, err
	}
	var tree *treeproof.Node

	if a.gloas(slot) {
		var b gloas.SignedBeaconBlock
		if err = d.UnmarshalSSZ(&b, raw); err != nil {
			return h, nil, err
		}
		m := b.Message
		h = beacon.Header{Slot: uint64(m.Slot), ProposerIndex: uint64(m.ProposerIndex), ParentRoot: common.Hash(m.ParentRoot), StateRoot: common.Hash(m.StateRoot)}
		tree, err = d.GetTree(m.Body)
	} else {
		var b electra.SignedBeaconBlock
		if err = d.UnmarshalSSZ(&b, raw); err != nil {
			return h, nil, err
		}
		m := b.Message
		h = beacon.Header{Slot: uint64(m.Slot), ProposerIndex: uint64(m.ProposerIndex), ParentRoot: common.Hash(m.ParentRoot), StateRoot: common.Hash(m.StateRoot)}
		tree, err = d.GetTree(m.Body)
	}
	if err != nil {
		return h, nil, err
	}
	if h.Slot != slot {
		return h, nil, errors.New("requested slot has no matching Beacon block")
	}
	h.BodyRoot = common.BytesToHash(tree.Hash())
	return h, tree, nil
}

// Build creates compact SSZ branches from full archived inputs. A summary
// opening also needs the state at the end of the block's historical period.
func (a Anchor) Build(slot uint64, stateSSZ, blockSSZ, periodSSZ []byte, h *types.Header) (Opening, error) {
	slotsPerRoot := a.Preset.HistoricalSlots()
	vectorDepth := bits.TrailingZeros64(slotsPerRoot)
	var p Opening
	if slot >= a.Slot || a.Slot/slotsPerRoot > 1<<summaryListDepth || h == nil {
		return p, errors.New("invalid history interval or missing execution header")
	}
	tree, err := a.stateTree(stateSSZ, a.Slot)
	if err != nil {
		return p, err
	}
	if common.BytesToHash(tree.Hash()) != a.StateRoot {
		return p, errors.New("archived checkpoint state root mismatch")
	}
	header, treeBody, err := a.blockTree(blockSSZ, slot)
	p.Block = l1source.BeaconHeader{Header: header}
	if err != nil {
		return p, err
	}
	p.ExecutionBranch, err = branch(treeBody, a.executionIndex(slot))
	if err != nil {
		return p, err
	}
	p.ExecutionRLP, err = rlp.EncodeToBytes(h)
	if err != nil {
		return p, err
	}
	field := a.blockRoots(a.Slot)
	if a.Slot-slot > slotsPerRoot {
		end := (slot/slotsPerRoot + 1) * slotsPerRoot
		period, err := a.stateTree(periodSSZ, end)
		if err != nil {
			return p, fmt.Errorf("historical period boundary: %w", err)
		}
		lower, err := branch(period, (a.blockRoots(end)<<vectorDepth)+slot%slotsPerRoot)
		if err != nil {
			return p, err
		}
		upper, err := branch(tree, a.summaryIndex(slot))
		if err != nil {
			return p, err
		}
		p.StateBranch = append(lower[:vectorDepth:vectorDepth], upper...)
	} else {
		p.StateBranch, err = branch(tree, (field<<vectorDepth)+slot%slotsPerRoot)
		if err != nil {
			return p, err
		}
	}
	_, err = a.Verify(p)
	return p, err
}

// VerifyBlock authenticates the execution hash of the registered block itself.
// That block is committed directly by the registration, outside the state's historical ring.
func (r Registration) VerifyBlock(registeredID common.Hash, version protocol.HistoryVersion, rules Rules, block []byte, execution common.Hash) error {
	a, err := r.Anchor(registeredID, version, rules)
	if err != nil {
		return err
	}
	h, tree, err := a.blockTree(block, r.Slot)
	if err != nil {
		return err
	}
	if h.Hash() != r.BlockRoot || h.StateRoot != r.StateRoot {
		return errors.New("signed block differs from registered checkpoint")
	}
	index := a.executionIndex(r.Slot)
	path, err := branch(tree, index)
	if err != nil {
		return err
	}
	return verifyBranch(h.BodyRoot, index, path, execution)
}
