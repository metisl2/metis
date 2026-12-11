// Publication observations are local operational evidence for one sender and frozen position.
package dapublisher

import (
	"io"

	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/da"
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

type publicationObservation struct {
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
}

func (o *publicationObservation) key() []byte {
	return fmt.Appendf(nil, "observation/%s/%s/%d", o.BatchID, o.Target.Key(), o.Index)
}

func (o *publicationObservation) load(db ethdb.KeyValueReader) error {
	found, err := db.Has(o.key())
	if err != nil || !found {
		return err
	}
	raw, err := db.Get(o.key())
	if err != nil {
		return err
	}
	expected := *o
	if err := json.Unmarshal(raw, o); err != nil {
		return err
	}
	if o.Target != expected.Target || o.Network != expected.Network || o.BatchID != expected.BatchID ||
		o.Index != expected.Index || o.Publisher != expected.Publisher {
		return errors.New("stored publication task differs from current target")
	}
	return nil
}

func (o *publicationObservation) put(w ethdb.KeyValueWriter) error {
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return w.Put(o.key(), b)
}

func (o *publicationObservation) save(db ethdb.KeyValueStore) error {
	if err := o.put(db); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

func (o *publicationObservation) reportIncluded(store ethdb.KeyValueStore, out io.Writer) error {
	if err := o.save(store); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, o.Included.TxHash)
	return err
}

func (o *publicationObservation) reconcile(receipt *types.Receipt) {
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

func Status(writer io.Writer, dir string, genesis common.Hash, contract common.Address, id common.Hash) error {
	base := filepath.Join(dir, genesis.Hex(), contract.Hex())
	accounts, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	out := json.NewEncoder(writer)
	for _, account := range accounts {
		if !account.IsDir() || !common.IsHexAddress(account.Name()) {
			continue
		}
		if err := writeObservations(filepath.Join(base, account.Name()), id, out); err != nil {
			return err
		}
	}
	return nil
}

func writeObservations(dir string, id common.Hash, out *json.Encoder) (err error) {
	db, err := pebble.New(dir, 16, 16, "", true)
	if err != nil {
		return fmt.Errorf("open offline journal for %s (this sender’s publish command must have exited): %w", filepath.Base(dir), err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	prefix := []byte("observation/" + id.Hex() + "/")
	it := db.NewIterator(prefix, nil)
	defer it.Release()
	for it.Next() {
		if err := out.Encode(json.RawMessage(it.Value())); err != nil {
			return err
		}
	}
	return it.Error()
}
