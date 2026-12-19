package dapublisher

import (
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/txmanager"
)

// A request is a coverage goal. A signed publication freezes one contiguous
// prefix of the outstanding work, which may be smaller than the request.
type blobRange struct {
	Offset uint32 `json:"offset"`
	Count  uint32 `json:"count"`
}

func (r blobRange) end() uint32 { return r.Offset + r.Count }
func (t Task) span() blobRange  { return blobRange{t.Index, max(t.Count, 1)} }
func (t Task) valid() bool {
	return t.BatchID != (common.Hash{}) && t.Index < da.MaxBatchBlobs && t.span().Count <= da.MaxBatchBlobs-t.Index
}

func (a *account) limit() int {
	n := min(params.BlobTxMaxBlobs, eip4844.MaxBlobsPerBlock(a.view.Chain, a.view.Head.Time))
	if a.MaxBlobsPerTx != 0 {
		n = min(n, int(a.MaxBlobsPerTx))
	}
	return n
}

func (a *account) position(batch common.Hash, index uint32) *publicationObservation {
	return &publicationObservation{BatchID: batch, Index: index, Publisher: a.Domain.Sender, Network: a.view.Network, Target: a.view.SettlementTarget}
}

func (a *account) member(index uint32) (*publicationObservation, error) {
	o := a.position(a.task.BatchID, index)
	if err := o.load(a.manager); err != nil {
		return nil, err
	}
	return o, nil
}

// Only the scheduler picks a starting position. Stop at the first gap,
// even when there is spare capacity later in the same Batch.
func contiguous(start, end uint32, mask *big.Int, limit int) blobRange {
	r := blobRange{Offset: start}
	for r.end() < end && int(r.Count) < limit && mask.Bit(int(r.end())) == 0 {
		r.Count++
	}
	return r
}

func (a *account) plan(ctx context.Context, p Permission) error {
	o := a.task
	a.positions = []*publicationObservation{o}
	end := blobCount(o.BatchHashes)
	if !a.resident {
		end = min(end, a.requestEnd)
	}
	if *p.LastIndex < end {
		end = *p.LastIndex + 1
	}
	limit := a.limit()
	if limit == 0 {
		return errors.New("no Blob capacity on Ethereum branch")
	}
	if end <= o.Index+1 || limit == 1 {
		return nil
	}
	mask, err := a.bitmap(ctx, o, a.view.Head)
	if err != nil {
		return err
	}
	span := contiguous(o.Index, end, mask, limit)
	if span.Count == 0 {
		return errViewChanged
	}
	for i := o.Index + 1; i < span.end(); i++ {
		next, err := a.member(i)
		if err != nil {
			return err
		}
		eligible, err := a.eligible(next, p)
		if err != nil {
			return err
		}
		if !eligible {
			break
		}
		next.bindIndex(o.BatchHashes, o.PreparedAt)
		next.reconcile(nil)
		a.positions = append(a.positions, next)
	}
	return nil
}

// Reconstruct the entire frozen group from the nonce, independently of
// task scan order or a later change to MaxBlobsPerTx.
func (a *account) restoreGroup(n uint64, r txmanager.Record) error {
	pub := r.Intent.Publication
	if !a.task.matches(pub) || pub.Offset != a.task.Index {
		return txmanager.ErrBusy
	}
	a.positions = []*publicationObservation{a.task}
	for j := 1; j < len(pub.VersionedHashes); j++ {
		o, err := a.member(pub.Offset + uint32(j))
		if err != nil {
			return err
		}
		if !o.matches(pub) {
			return txmanager.ErrBusy
		}
		o.adopt(n, r)
		a.positions = append(a.positions, o)
	}
	return nil
}

// Shrink only an unsigned candidate. Preserve verified commitments and proofs.
func shorterPublication(tx *types.Transaction, o *publicationObservation) (*types.Transaction, error) {
	n := len(tx.BlobHashes()) - 1
	m, err := da.DecodeManifest(tx.Data()[4 : 4+da.ManifestABIBytes])
	if err != nil {
		return nil, err
	}
	data, err := publicationData(m, o.BatchHashes, o.Index, n)
	if err != nil {
		return nil, err
	}
	sc := tx.BlobTxSidecar()
	return types.NewTx(&types.BlobTx{
		ChainID: uint256.MustFromBig(tx.ChainId()), Nonce: tx.Nonce(),
		GasTipCap: uint256.MustFromBig(tx.GasTipCap()), GasFeeCap: uint256.MustFromBig(tx.GasFeeCap()),
		BlobFeeCap: uint256.MustFromBig(tx.BlobGasFeeCap()), Gas: tx.Gas(), To: *tx.To(), Value: new(uint256.Int),
		Data: data, BlobHashes: tx.BlobHashes()[:n],
		Sidecar: types.NewBlobTxSidecar(sc.Version, sc.Blobs[:n], sc.Commitments[:n], sc.Proofs[:n*kzg4844.CellProofsPerBlob]),
	}), nil
}

func (a *account) eligible(next *publicationObservation, p Permission) (bool, error) {
	o := a.task
	if a.resident {
		tracked, err := a.manager.Tracked(next.key())
		if err != nil {
			return false, err
		}
		if !tracked {
			return false, nil
		}
	}
	if next.VersionedHash != (common.Hash{}) && !slices.Equal(next.BatchHashes, o.BatchHashes) {
		return false, errors.New("inconsistent frozen batch index")
	}
	// A consumed round needs fresh permission for each position. A higher
	// unresolved round still owns its nonce even after a reorg.
	n := next.LatestNonce
	if n == nil {
		n = next.Nonce
	}
	if n != nil {
		prior, err := a.manager.Record(*n)
		if err != nil {
			return false, err
		}
		if !next.matches(prior.Intent.Publication) || prior.Included == nil || prior.Intent.Authorization == p.Authorization ||
			(!prior.Included.External && prior.Included.Status != types.ReceiptStatusFailed) {
			return false, nil
		}
	}
	return true, nil
}

// Both lists are bounded by the verified Batch manifest (at most 133).
func blobCount(hashes []common.Hash) uint32 {
	return uint32(len(hashes)) // #nosec G115 -- validated Manifest or subset
}

// One verified local event covers all still-active members of the same round.
// Keep a newer liability or a retired watch independent of this observation.
func (a *account) observeGroup(receipt *types.Receipt, mask *big.Int) error {
	span := a.task.Included.Publication
	if span.Count == 1 {
		return nil
	}
	members := []*publicationObservation{a.task}
	for i := span.Offset; i < span.end(); i++ {
		if i == a.task.Index {
			continue
		}
		if mask.Bit(int(i)) == 0 {
			return errViewChanged
		}
		o, err := a.member(i)
		if err != nil {
			return err
		}
		active, err := a.manager.Tracked(o.key())
		if err != nil {
			return err
		}
		if !active || o.Nonce == nil || *o.Nonce != *a.task.Nonce || !slices.Contains(o.SignedVersions, receipt.TxHash) || o.signedRange(receipt.TxHash) != span {
			continue
		}
		if err := o.recordCarrier(receipt); err != nil {
			return err
		}
		members = append(members, o)
	}
	a.positions = members
	return nil
}
