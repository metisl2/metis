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
	Search                 *carrierSearch `json:",omitempty"`
	ProvisionalNonce       *uint64        `json:",omitempty"`
	LatestNonce            *uint64        `json:",omitempty"`
	PreviousNonces         []uint64       `json:",omitempty"`
	Nonce                  *uint64
	Authorization          common.Hash
	Target                 da.SettlementTarget
	Network                common.Hash
	BatchHashes            []common.Hash `json:",omitempty"`
	BlobHashes             []common.Hash `json:",omitempty"`
	SignedVersions         []common.Hash `json:",omitempty"`
	BatchID                common.Hash
	Index                  uint32
	BatchBlobCount         int
	Publisher              common.Address
	PreparedAt             time.Time
	FirstBroadcastAttempt  *broadcastObservation
	FirstBroadcastObserved *broadcastObservation
	Included               *inclusionObservation
	PastInclusions         []inclusionObservation
	LastCheckedAt          time.Time

	// Derived from this round's coverage and local nonce, never journaled.
	operatorRecoveryRequired bool
}

func (o *publicationObservation) key() string {
	return fmt.Sprintf("publication/%s/%s/%s/%d", o.Network, o.Target.Key(), o.BatchID, o.Index)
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
	return p != nil && p.BatchID == o.BatchID && p.Index == o.Index && p.Target == o.Target.Key() && p.Network == o.Network && len(o.BlobHashes) == 1 && p.Commitment == o.BlobHashes[0]
}

func (o *publicationObservation) save(m *txmanager.Manager) error {
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return m.SaveTask(o.key(), b)
}

func (o *publicationObservation) saveTracked(m *txmanager.Manager, active bool) error {
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return m.SaveTrackedTask(o.key(), b, active)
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
