// Publication observations are local operational evidence for one sender and frozen position.
package dapublisher

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/txmanager"
)

type broadcastObservation struct {
	TxHash     common.Hash
	ObservedAt time.Time
}

type inclusionObservation struct {
	Publication blobRange
	broadcastObservation
	BlockHash          common.Hash
	BlockNumber        uint64
	TransactionIndex   uint
	NoLongerObservedAt *time.Time `json:",omitempty"`
}

// A candidate is a lookup hint. Its receipt and Blob evidence must
// still be verified at the next observation.
type carrierCandidate struct {
	TxHash, BlockHash common.Hash
}

// A descending search can outlive the observation deadline. The initial
// head authenticates the history already searched when the next round starts.
type carrierSearch struct {
	AnchorHeight uint64
	AnchorHash   common.Hash
	Next         uint64
	Window       uint64
	NextVersion  int
	NextLog      int
	Retry        *carrierCandidate `json:",omitempty"`
}

type publicationObservation struct {
	Search                   *carrierSearch `json:",omitempty"`
	ProvisionalNonce         *uint64        `json:",omitempty"`
	LatestNonce              *uint64        `json:",omitempty"`
	PreviousNonces           []uint64       `json:",omitempty"`
	Nonce                    *uint64
	Authorization            common.Hash
	Target                   da.SettlementTarget
	Network                  common.Hash
	Manifest                 da.BatchManifest          `json:"-"`
	BatchHashes              []common.Hash             `json:"-"`
	VersionedHash            common.Hash               `json:",omitzero"`
	SignedRanges             map[common.Hash]blobRange `json:",omitempty"`
	SignedVersions           []common.Hash             `json:",omitempty"`
	BatchID                  common.Hash
	Index                    uint32
	BatchBlobCount           int
	Publisher                common.Address
	PreparedAt               time.Time
	FirstBroadcastAttempt    *broadcastObservation
	FirstBroadcastObserved   *broadcastObservation
	Included                 *inclusionObservation
	PastInclusions           []inclusionObservation
	LastCheckedAt            time.Time
	RegistrationMissingSince time.Time `json:",omitzero"`

	// Derived from this round's coverage and local nonce, never journaled.
	operatorRecoveryRequired bool
}

func (o *publicationObservation) bindIndex(manifest da.BatchManifest, hashes []common.Hash, preparedAt time.Time) {
	o.Manifest = manifest
	o.BatchHashes = hashes
	o.BatchBlobCount = len(hashes)
	o.VersionedHash = hashes[o.Index]
	o.PreparedAt = preparedAt
}

func (o *publicationObservation) key() string {
	return fmt.Sprintf("publication/%s/%s/%s/%03d", o.Network, o.Target.Key(), o.BatchID, o.Index)
}

func (o *publicationObservation) load(m *txmanager.Manager) error {
	b, err := m.Task(o.key())
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var stored publicationObservation
	if err = json.Unmarshal(b, &stored); err != nil {
		return err
	}
	if o.key() != stored.key() || o.Publisher != stored.Publisher {
		return errors.New("publication task identity mismatch")
	}
	*o = stored
	if o.VersionedHash != (common.Hash{}) {
		data, e := m.Task(o.indexKey())
		if e != nil {
			return e
		}
		var index batchIndex
		if e = json.Unmarshal(data, &index); e != nil {
			return e
		}
		id, e := index.Manifest.ID()
		if e != nil || id != o.BatchID || index.Manifest.NetworkInstanceID != o.Network || index.Manifest.VerifyBlobHashes(index.Hashes) != nil || len(index.Hashes) != o.BatchBlobCount || int(o.Index) >= len(index.Hashes) || index.Hashes[o.Index] != o.VersionedHash {
			return errors.New("invalid frozen publication index")
		}
		o.Manifest, o.BatchHashes = index.Manifest, index.Hashes
	}
	// A crash can leave a proposed nonce without a signing request. Keep
	// the consumed round until the journal confirms this task owns the new one.
	if n := o.ProvisionalNonce; n != nil {
		r, e := m.Record(*n)
		if e != nil && !errors.Is(e, pebble.ErrNotFound) {
			return e
		}
		if o.matches(r.Intent.Publication) {
			o.adopt(*n, r)
		}
		o.ProvisionalNonce = nil
	}
	return nil
}

func (o *publicationObservation) matches(p *txmanager.Publication) bool {
	return p != nil && p.BatchID == o.BatchID && p.Target == o.Target.Key() && p.Network == o.Network &&
		o.Index >= p.Offset && int(o.Index-p.Offset) < len(p.VersionedHashes) && o.VersionedHash == p.VersionedHashes[o.Index-p.Offset]
}

func (o *publicationObservation) signedRange(hash common.Hash) blobRange {
	if span, ok := o.SignedRanges[hash]; ok {
		return span
	}
	return blobRange{o.Index, 1}
}

type batchIndex struct {
	Manifest da.BatchManifest
	Hashes   []common.Hash
}

func (o *publicationObservation) indexKey() string { return "batch-index/" + o.BatchID.Hex() }

// Persist the immutable index once per Batch, before any position can reference it.
func (o *publicationObservation) saveIndex(m *txmanager.Manager) error {
	if len(o.BatchHashes) == 0 {
		return nil
	}
	if _, err := m.Task(o.indexKey()); !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	b, err := json.Marshal(batchIndex{o.Manifest, o.BatchHashes})
	if err != nil {
		return err
	}
	return m.SaveTask(o.indexKey(), b)
}

func (o *publicationObservation) save(m *txmanager.Manager) error {
	if err := o.saveIndex(m); err != nil {
		return err
	}
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return m.SaveTask(o.key(), b)
}

func trackedPositions(positions []*publicationObservation, active bool) ([]txmanager.TrackedTask, error) {
	updates := make([]txmanager.TrackedTask, 0, len(positions))
	for _, o := range positions {
		b, err := json.Marshal(o)
		if err != nil {
			return nil, err
		}
		updates = append(updates, txmanager.TrackedTask{Key: o.key(), Data: b, Active: active})
	}
	return updates, nil
}

func savePositions(m *txmanager.Manager, positions []*publicationObservation, active bool) error {
	if err := positions[0].saveIndex(m); err != nil {
		return err
	}
	updates, err := trackedPositions(positions, active)
	if err != nil {
		return err
	}
	return m.SaveTrackedTasks(updates...)
}

func (o *publicationObservation) saveTracked(m *txmanager.Manager, active bool) error {
	return savePositions(m, []*publicationObservation{o}, active)
}

func (o *publicationObservation) reconcile(receipt *types.Receipt) {
	// Only a completed observation can discard the search after a match.
	o.Search = nil
	now := time.Now().UTC()
	o.LastCheckedAt = now
	if o.Included != nil {
		if receipt != nil && o.Included.TxHash == receipt.TxHash && o.Included.BlockHash == receipt.BlockHash {
			return
		}
		o.Included.NoLongerObservedAt = &now
		o.PastInclusions = append(o.PastInclusions, *o.Included)
		o.Included = nil
	}
	if receipt != nil {
		if o.FirstBroadcastObserved == nil && (slices.Contains(o.SignedVersions, receipt.TxHash) || o.FirstBroadcastAttempt != nil && o.FirstBroadcastAttempt.TxHash == receipt.TxHash) {
			o.FirstBroadcastObserved = &broadcastObservation{receipt.TxHash, now}
		}
		o.Included = &inclusionObservation{broadcastObservation: broadcastObservation{receipt.TxHash, now},
			BlockHash: receipt.BlockHash, BlockNumber: receipt.BlockNumber.Uint64(), TransactionIndex: receipt.TransactionIndex}
	}
}
