package dapublisher

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/txmanager"
)

type BlobRange struct {
	Offset uint32 `json:"offset"`
	Count  uint32 `json:"count"`
}

func (t Task) valid() bool {
	return t.BatchID != (common.Hash{}) && t.GroupIndex < da.MaxGroups && (!t.All || t.GroupIndex == 0)
}

func (a *publicationRound) position(batch common.Hash, g uint32) *publicationObservation {
	// Loading an existing Watch restores its original dispatch mode. Discovery
	// may select the same group without consuming an explicit queue entry.
	return &publicationObservation{Indexed: a.Indexed, BatchID: batch, GroupIndex: g, Publisher: a.Domain.Sender, Network: a.view.Network, Target: a.view.SettlementTarget}
}

// Only frozen transaction facts are converted back to a group number.
func (a *publicationRound) fromPublication(p *txmanager.Publication) (*publicationObservation, error) {
	if p == nil || p.Target != a.view.Key() || p.Network != a.view.Network || p.Offset >= da.MaxBatchBlobs || p.Offset%da.BlobsPerGroup != 0 {
		return nil, txmanager.ErrBusy
	}
	o := a.position(p.BatchID, p.Offset/da.BlobsPerGroup)
	if err := o.load(a.manager); err != nil {
		return nil, err
	}
	if !o.matches(p) {
		return nil, txmanager.ErrBusy
	}
	return o, nil
}

// The shared index has already validated both the Batch and g.
func (o *publicationObservation) span() BlobRange {
	offset, count, _ := da.GroupBounds(len(o.BatchHashes), int(o.GroupIndex))
	return BlobRange{uint32(offset), uint32(count)} // #nosec G115 -- group and extent are bounded by the 256-Blob Batch limit.
}
func (o *publicationObservation) hashes() []common.Hash {
	r := o.span()
	return o.BatchHashes[r.Offset : r.Offset+r.Count]
}
func (o *publicationObservation) covered(bitmap *big.Int) bool {
	mask, err := da.GroupMask(len(o.BatchHashes), int(o.GroupIndex))
	return err == nil && new(big.Int).And(bitmap, mask).Cmp(mask) == 0
}

var errCapacity = errors.New("insufficient Ethereum Blob capacity for complete group")

func (a *publicationAction) checkCapacity() error {
	limit := min(params.BlobTxMaxBlobs, eip4844.MaxBlobsPerBlock(a.view.Chain, a.view.Head.Time))
	if len(a.task.hashes()) > limit {
		return errCapacity
	}
	return nil
}
