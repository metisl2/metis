package da

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

type failPreparedRead struct {
	ethdb.KeyValueStore
	key []byte
	err error
}

func (db failPreparedRead) Get(key []byte) ([]byte, error) {
	if bytes.Equal(key, db.key) {
		return nil, db.err
	}
	return db.KeyValueStore.Get(key)
}

func TestPreparedMetadataReplanning(t *testing.T) {
	raw, heads := mixedRecords(t)
	load := func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil }
	owner := SettlementTarget{Instance: common.Hash{1}}
	next := SettlementTarget{Instance: common.Hash{2}}
	for _, damage := range []string{"missing", "truncated", "wrong blob hash", "missing PreparedAt", "wrong parent", "storage error"} {
		t.Run(damage, func(t *testing.T) {
			dir := t.TempDir()
			a, err := OpenArchive(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if a != nil {
					_ = a.Close()
				}
			}()
			policy := CollectionPolicy{Through: 1, MaxWait: time.Minute, ReadInstalled: load}
			collect := func(target SettlementTarget) (Prepared, error) {
				return a.Collect(t.Context(), heads[0], target, v1Schedule, policy, load)
			}
			old, err := collect(owner)
			if err != nil {
				t.Fatal(err)
			}
			key := objectKey('m', old.ID)
			original, err := a.db.Get(key)
			if err != nil {
				t.Fatal(err)
			}
			policy.Through = 2
			switch damage {
			case "storage error":
				failure := errors.New("prepared metadata read failed")
				a.db = failPreparedRead{a.db, key, failure}
				if _, err := collect(next); !errors.Is(err, failure) {
					t.Fatal("optional reuse masked storage error", err)
				}
				return
			case "missing":
				err = a.db.Delete(key)
			case "truncated":
				err = a.db.Put(key, original[:len(original)-1])
			case "wrong blob hash", "missing PreparedAt", "wrong parent":
				bad := old
				switch damage {
				case "wrong parent":
					bad.Parent.ConsensusRoot[0] ^= 1
				case "wrong blob hash":
					bad.BlobVersionedHashes = []common.Hash{{}}
				case "missing PreparedAt":
					bad.PreparedAt = time.Time{}
				}
				data, marshalErr := json.Marshal(bad)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				err = a.db.Put(key, data)
			}
			if err != nil {
				t.Fatal(err)
			}
			policy.Through = 1
			if _, err := collect(owner); err == nil {
				t.Error("returned damaged metadata for the original BatchID")
			}
			policy.Through = 2
			if _, err := collect(owner); err == nil {
				t.Error("accepted damaged metadata for the original task")
			}
			independent, err := collect(next)
			if err != nil || independent.ID == old.ID || independent.Manifest.EndHeight != 2 {
				t.Error("independent H1-H2 collection blocked", err)
			}

			// A probe miss can reproduce H1 even when a different task is now selected.
			policy.Through = 1
			policy.ReadInstalled = nil
			if got, err := collect(SettlementTarget{Instance: common.Hash{3}}); err == nil {
				t.Errorf("reissued frozen ID %s at %v (original %v)", got.ID, got.PreparedAt, old.PreparedAt)
			}
			if deadline, _, err := a.SealExpiredCollection(t.Context(), v1Schedule); err != nil || !deadline.IsZero() {
				t.Error("duplicate collection left active", deadline, err)
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			a, err = OpenArchive(dir, false)
			if err != nil {
				t.Fatal("duplicate blocked writable restart", err)
			}
			page, err := a.List(0)
			if err != nil || !reflect.DeepEqual(page.IDs, []common.Hash{old.ID, independent.ID}) {
				t.Error("duplicate changed the prepared index", page, err)
			}
			if damage == "wrong parent" {
				bad, err := a.Get(old.ID)
				if err != nil || bad.Parent == heads[0] || !errors.Is(a.verifyFrozen(bad, v1Schedule), errUnusableArtifact) {
					t.Error("accepted a different parent for the original ID", err)
				}
			} else if _, err := a.Get(old.ID); err == nil {
				t.Error("recreated missing or damaged metadata")
			}
			if got, err := a.Get(independent.ID); err != nil || !reflect.DeepEqual(got, independent) {
				t.Error("independent batch changed", err)
			}
			if err := a.db.Put(key, original); err != nil {
				t.Fatal(err)
			}
			policy.Through = 2
			if got, err := collect(owner); err != nil || !reflect.DeepEqual(got, old) {
				t.Fatal("original task or PreparedAt changed", err)
			}
		})
	}
}

func TestFrozenForkUnavailableSelection(t *testing.T) {
	raw, heads := mixedRecords(t)
	ctx := t.Context()
	target := func(id byte) SettlementTarget { return SettlementTarget{Instance: common.Hash{id}} }
	for _, mode := range []string{"missing metadata", "storage failure"} {
		t.Run(mode, func(t *testing.T) {
			a, err := OpenArchive(t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			freeze := func(start, end uint64, id byte) Prepared {
				t.Helper()
				p, err := a.Collect(ctx, heads[start-1], target(id), v1Schedule, CollectionPolicy{Through: end, MaxWait: time.Minute},
					func(_ context.Context, h uint64) ([]byte, error) { return raw[h], nil })
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			long := freeze(1, 3, 1)
			tail := freeze(4, 4, 1)
			short := freeze(1, 2, 2)
			// Target 3 already owns H3-H4 after an earlier H2 acceptance.
			// After rollback to H0 only the shorter fork encounters that slot.
			prior := freeze(3, 4, 3)
			key := objectKey('m', prior.ID)
			readFailure := errors.New("read failed")
			if mode == "storage failure" {
				a.db = failPreparedRead{a.db, key, readFailure}
			} else if err := a.db.Delete(key); err != nil {
				t.Fatal(err)
			}
			policy := CollectionPolicy{Through: 4, MaxWait: time.Minute, InstalledHead: func(_ context.Context, h uint64) (protocol.Head, error) { return heads[h], nil }}
			got, err := a.SelectFrozenChain(ctx, heads[0], target(3), v1Schedule, policy)
			if mode == "storage failure" {
				if !errors.Is(err, readFailure) {
					t.Fatal("masked storage failure", err)
				}
				return
			}
			if err != nil || len(got) != 2 || got[0].ID != long.ID || got[1].ID != tail.ID {
				t.Fatal("lost complete path", err)
			}
			owners, err := a.inputOwners(short)
			if err != nil || owners[target(3).Key()] {
				t.Fatal("acquired custody of unused path", owners, err)
			}
			slot := taskSlot(3, target(3))
			if id, err := a.db.Get(slot); err != nil || !bytes.Equal(id, prior.ID[:]) {
				t.Fatal("replaced damaged selection", err)
			}
			if _, err := a.Collect(ctx, heads[2], target(3), v1Schedule, policy, nil); !errors.Is(err, errUnusableArtifact) {
				t.Fatal("ignored required selection", err)
			}
		})
	}
}
