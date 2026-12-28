package chainview

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type Records struct {
	headerByHash func(common.Hash) *types.Header
	head         protocol.Head
	image        *genesis.Image
	historyBase  *protocol.Head
	cl           recordStore
	anchorRoot   common.Hash
}

type recordStore interface {
	ethdb.KeyValueReader
	ethdb.Iteratee
}

func NewRecords(head protocol.Head, image *genesis.Image, base *protocol.Head, cl recordStore, anchorRoot common.Hash, headerByHash func(common.Hash) *types.Header) Records {
	return Records{headerByHash, head, image, base, cl, anchorRoot}
}

func (r Records) Head() protocol.Head { return r.head }

// HistoryBaseHeight is the snapshot height preceding local replay history.
func (n Records) HistoryBaseHeight() uint64 {
	if n.historyBase != nil {
		return n.historyBase.H
	}
	return 0
}

// FirstRecord reports the first retained replay input, or zero for an empty range.
func (n Records) FirstRecord() uint64 {
	if n.head.H == 0 || n.historyBase != nil && n.head.H == n.historyBase.H {
		return 0
	}
	if n.historyBase != nil {
		return n.historyBase.H + 1
	}
	return 1
}

// FirstReplay returns the complete native suffix for a pinned historical view.
func (n Records) FirstReplay(end uint64) (uint64, error) {
	first := n.FirstRecord()
	if first == 0 || first > end {
		return 0, nil
	}
	err := storage.CheckPublicPenalties(n.cl, first, end, func(h uint64) error {
		first = h + 1
		if h == end {
			first = 0
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return first, nil
}

func (n Records) FirstSignedRecord() (uint64, error) {
	first := n.FirstRecord()
	if first == 0 {
		return 0, nil
	}
	return storage.FirstSignedRecord(n.cl, first, n.head.H)
}

var ErrSignedRecordUnavailable = storage.ErrSignedRecordUnavailable

// InstalledRecord reads the original signed bytes for a published height.
func (n Records) InstalledRecord(height uint64) ([]byte, error) {
	if height == 0 || height > n.head.H || (n.historyBase != nil && height <= n.historyBase.H) {
		return nil, errors.New("height outside installed history")
	}
	return storage.ReadSignedRecord(n.cl, height)
}

func (n Records) checkReplayHeight(height uint64) error {
	if height == 0 || height > n.head.H || n.historyBase != nil && height <= n.historyBase.H {
		return errors.New("height outside installed history")
	}
	return nil
}

func (n Records) InstalledPublicReplay(height uint64) (protocol.PublicReplay, error) {
	if err := n.checkReplayHeight(height); err != nil {
		return protocol.PublicReplay{}, err
	}
	p, err := storage.LoadPublicReplay(n.cl, height)
	if err != nil {
		return protocol.PublicReplay{}, err
	}
	if p.Header().NetworkInstanceID != n.image.NetworkInstanceID() {
		return protocol.PublicReplay{}, errors.New("installed replay belongs to another network")
	}
	return p, nil
}

func (n Records) InstalledReplay(height uint64) (storage.ReplayRow, error) {
	if err := n.checkReplayHeight(height); err != nil {
		return storage.ReplayRow{}, err
	}
	row, err := storage.LoadReplay(n.cl, height)
	if err != nil {
		return storage.ReplayRow{}, err
	}
	if row.Public().Header().NetworkInstanceID != n.image.NetworkInstanceID() {
		return storage.ReplayRow{}, errors.New("installed replay belongs to another network")
	}
	return row, nil
}

func (n Records) InstalledNativeReplay(height uint64) (protocol.NativeReplay, error) {
	row, err := n.InstalledReplay(height)
	if err != nil {
		return protocol.NativeReplay{}, err
	}
	return row.RequireNative()
}

// ReplayAvailability is a discovery hint for a pinned history view. A
// mandatory native input error fails the request. Missing or damaged
// optional witnesses only make the signed representation unavailable.
func (n Records) ReplayAvailability(height uint64) (protocol.NativeReplay, bool, error) {
	row, err := n.InstalledReplay(height)
	if err != nil {
		return protocol.NativeReplay{}, false, err
	}
	f, err := row.RequireNative()
	if err != nil {
		return protocol.NativeReplay{}, false, err
	}
	return f, storage.CheckSignedRecord(n.cl, row) == nil, nil
}

func (n Records) SignedHeaderAt(height uint64) (protocol.SignedHeader, error) {
	if height == 0 || height > n.head.H || (n.historyBase != nil && height <= n.historyBase.H) {
		return protocol.SignedHeader{}, errors.New("height outside installed history")
	}
	return storage.ReadSignedHeader(n.cl, height)
}

// InstalledHeadAt returns the common commit identity at a published consensus height.
func (n Records) InstalledHeadAt(height uint64) (protocol.Head, error) {
	if n.historyBase != nil {
		if height == n.historyBase.H {
			return *n.historyBase, nil
		}
		if height < n.historyBase.H {
			return protocol.Head{}, errors.New("consensus history before snapshot unavailable")
		}
	}
	if height == n.head.H {
		return n.head, nil
	}
	if height == 0 {
		return n.GenesisHead(), nil
	}
	replay, err := n.InstalledPublicReplay(height)
	if err != nil {
		return protocol.Head{}, err
	}
	return n.HeadAt(replay.Header())
}

// BlockIDAt returns the committed identity used to reconcile overlapping histories.
func (n Records) BlockIDAt(height uint64) (common.Hash, error) {
	if height > n.head.H {
		return common.Hash{}, errors.New("unpublished height")
	}
	if height == n.head.H {
		return n.head.BlockID, nil
	}
	if height == 0 {
		return n.image.Commitments.GenesisBlockID, nil
	}
	id, err := n.cl.Get(storage.CommitKey(height))
	return common.BytesToHash(id), err
}

// HeadAt reads a fixed published common head alongside its archived record.
func (n Records) HeadAt(h protocol.ResultHeader) (protocol.Head, error) {
	if h.Height > n.head.H {
		return protocol.Head{}, errors.New("unpublished height")
	}
	id, err := n.BlockIDAt(h.Height)
	if err != nil {
		return protocol.Head{}, err
	}
	el := n.headerByHash(h.ExecutionHash)
	if el == nil || el.Number == nil || !el.Number.IsUint64() || el.Hash() != h.ExecutionHash {
		return protocol.Head{}, storage.ErrInstalledHeaderUnavailable
	}
	return protocol.Head{H: h.Height, E: el.Number.Uint64(), Time: h.Time, BlockID: id, ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: el.Root}, nil
}

func (n Records) GenesisHead() protocol.Head {
	c := n.image.Commitments
	return protocol.Head{E: n.image.Execution.Number, Time: n.image.Execution.Timestamp, BlockID: c.GenesisBlockID, ConsensusRoot: c.ConsensusStateRoot, ExecutionHash: c.ExecutionBlockHash, ExecutionRoot: c.ExecutionStateRoot}
}

// HasWitness reports availability separately from the retained signed header.
func (n Records) HasWitness(h uint64) (bool, error) {
	if h > n.head.H {
		return false, nil
	}
	return n.cl.Has(storage.WitnessKey(h))
}
