package chainview

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Authentication checks material skipped by state replay. Callbacks are
// pinned to the same history as the reader. They use the underlying raw
// records when checking commitments, never their own authenticated view.
type Authentication interface {
	Replay(context.Context, uint64) (protocol.ReplayRecord, error)
	Signed(context.Context, uint64, []byte) error
	Header(context.Context, protocol.SignedHeader) error
	Endpoint(context.Context, uint64) (protocol.Head, error)
}

type Records struct {
	ctx          context.Context
	auth         Authentication
	through      uint64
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
	return Records{ctx: context.Background(), headerByHash: headerByHash, head: head, image: image, historyBase: base, cl: cl, anchorRoot: anchorRoot}
}

// AuthenticateThrough binds a local verifier for records above the import
// boundary through the checkpoint. Subsequent heights were fully executed.
func (r Records) AuthenticateThrough(through uint64, auth Authentication) Records {
	r.through, r.auth = through, auth
	return r
}

func (r Records) WithContext(ctx context.Context) Records {
	r.ctx = ctx
	return r
}

func (r Records) deferred(h uint64) bool {
	return r.auth != nil && h > r.HistoryBaseHeight() && h <= r.through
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
	raw, err := storage.ReadSignedRecord(n.cl, height)
	if err == nil && n.deferred(height) {
		if err = n.auth.Signed(n.ctx, height, raw); err != nil {
			return nil, err
		}
	}
	return raw, err
}

// InstalledReplay returns the canonical source inputs at a jointly installed height.
func (n Records) InstalledReplay(height uint64) (protocol.ReplayRecord, error) {
	if height == 0 || height > n.head.H || (n.historyBase != nil && height <= n.historyBase.H) {
		return protocol.ReplayRecord{}, errors.New("height outside installed history")
	}
	if n.deferred(height) {
		return n.auth.Replay(n.ctx, height)
	}
	raw, err := storage.ReadRequired(n.cl, storage.ReplayKey(height))
	if err != nil {
		return protocol.ReplayRecord{}, err
	}
	var replay protocol.ReplayRecord
	err = protocol.UnmarshalSSZ(&replay, raw)
	if err == nil && replay.Header.Height != height {
		return protocol.ReplayRecord{}, errors.New("replay height differs from installed row")
	}
	return replay, err
}

func (n Records) SignedHeaderAt(height uint64) (protocol.SignedHeader, error) {
	if height == 0 || height > n.head.H || (n.historyBase != nil && height <= n.historyBase.H) {
		return protocol.SignedHeader{}, errors.New("height outside installed history")
	}
	header, err := storage.ReadSignedHeader(n.cl, height)
	if err == nil && n.deferred(height) {
		if header.Header.Height != height {
			return protocol.SignedHeader{}, errors.New("signed header height differs from installed row")
		}
		if err = n.auth.Header(n.ctx, header); err != nil {
			return protocol.SignedHeader{}, err
		}
	}
	return header, err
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
	if n.deferred(height) {
		return n.auth.Endpoint(n.ctx, height)
	}
	if height == n.head.H {
		return n.head, nil
	}
	if height == 0 {
		return n.GenesisHead(), nil
	}
	replay, err := n.InstalledReplay(height)
	if err != nil {
		return protocol.Head{}, err
	}
	return n.HeadAt(replay.Header)
}

// BlockIDAt returns the committed identity used to reconcile overlapping histories.
func (n Records) BlockIDAt(height uint64) (common.Hash, error) {
	if height > n.head.H {
		return common.Hash{}, errors.New("unpublished height")
	}
	if n.deferred(height) {
		h, err := n.InstalledHeadAt(height)
		return h.BlockID, err
	}
	if height == n.head.H {
		return n.head.BlockID, nil
	}
	if height == 0 {
		return n.image.Commitments.GenesisBlockID, nil
	}
	id, err := storage.ReadRequired(n.cl, storage.CommitKey(height))
	if err == nil && len(id) != common.HashLength {
		return common.Hash{}, errors.New("invalid installed commit")
	}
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
	if n.image != nil {
		root, err := protocol.HashTreeRoot(&h)
		if err != nil || h.NetworkInstanceID != n.image.NetworkInstanceID() || common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root))) != id {
			return protocol.Head{}, errors.Join(err, errors.New("result header differs from installed commit"))
		}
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
