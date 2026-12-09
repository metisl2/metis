package publication

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/l1source"
)

// FrozenEvidence is the checked, immutable byte set about to be exposed.
type FrozenEvidence struct {
	Manifest                         Manifest
	Snapshot                         indexer.Snapshot
	Accepted                         common.Hash
	Root, Evidence, Finality, Record []byte
}

// RouteCheck rechecks the current authorized route. Ordinary errors, including
// a reversible verifier rejection, leave the exact job frozen for retry.
// A future authority with an irreversible authenticated retirement can supply
// its verified evidence through Retirement. The fresh route supplies none.
type RouteCheck func(context.Context, FrozenEvidence) (*Retirement, error)
type Retirement struct {
	RootRef        common.Hash
	Reason         string
	FinalizedBlock common.Hash
	Proof          []byte
}

type superseded struct {
	Fact   Retirement
	Domain common.Hash
}

func (s *superseded) Error() string { return "superseded unpublished: " + s.Fact.Reason }

func stageVisibilityKey(m Manifest) []byte { return []byte("root-write/" + m.RootRef.Hex()) }
func supersededKey(t Task) []byte {
	return []byte("superseded-unpublished/" + t.Manifest.RootRef.Hex())
}

func (s Store) publicRef(ctx context.Context, m Manifest, ref []byte) (bool, error) {
	key := fmt.Sprintf(rootRefObjectPath, m.RootRef)
	raw, _, err := s.read(ctx, key, int64(len(ref)))
	if err == nil {
		if !bytes.Equal(raw, ref) {
			return false, errors.New("conflicting public RootRef")
		}
		return true, nil
	}
	if !code(err, "NoSuchKey", "NotFound") {
		return false, err
	}
	for _, dir := range catalogDirs(m) {
		marker, _, err := s.read(ctx, dir+"/members/"+m.RootRef.Hex(), common.HashLength)
		if err == nil {
			if !bytes.Equal(marker, m.RootRef[:]) {
				return false, errors.New("conflicting root membership marker")
			}
			return true, nil
		}
		if !code(err, "NoSuchKey", "NotFound") {
			return false, err
		}
		found, err := s.catalogContains(ctx, dir, m.RootRef)
		if found || err != nil {
			return found, err
		}
	}
	raw, _, err = s.read(ctx, fmt.Sprintf("v1/trees/%s/epochs/%d/latest.json", m.Tree, m.Epoch), metadataLimit)
	if code(err, "NoSuchKey", "NotFound") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var latest Manifest
	err = json.Unmarshal(raw, &latest)
	return latest.RootRef == m.RootRef, err
}

func (s Store) catalogContains(ctx context.Context, dir string, ref common.Hash) (bool, error) {
	raw, _, err := s.read(ctx, dir+"/index.json", metadataLimit)
	if code(err, "NoSuchKey", "NotFound") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var head catalogHead
	if err = json.Unmarshal(raw, &head); err != nil {
		return false, err
	}
	for at := &head.Page; at != nil; {
		data, _, err := s.read(ctx, dir+"/pages/"+at.Hex()+".json", metadataLimit)
		if err != nil {
			return false, err
		}
		if crypto.Keccak256Hash(data) != *at {
			return false, errors.New("catalog page digest mismatch")
		}
		var page catalogPage
		if err = json.Unmarshal(data, &page); err != nil {
			return false, err
		}
		if page.RootRef == ref {
			return true, nil
		}
		at = page.Previous
	}
	return false, nil
}

// If revalidation fails, consult both origins before classifying the frozen job.
// A previous ambiguous PUT may still be in flight; two negative GETs cannot
// fence it. Only observed public history or a successful retry resolves it.
func reconcileRoute(ctx context.Context, m Manifest, domain common.Hash, ref []byte, ledger *pebble.DB, stores [2]Store, fact *Retirement, routeErr error) (bool, error) {
	published := false
	for _, s := range stores {
		seen, err := s.publicRef(ctx, m, ref)
		if err != nil {
			return false, errors.Join(routeErr, err)
		}
		published = published || seen
	}
	// A durable positive observation survives a later loss of both physical copies.
	for _, key := range [][]byte{confirmedKey(m), completedKey(Task{Manifest: m})} {
		_, c, err := ledger.Get(key)
		if err == nil {
			_ = c.Close()
			published = true
			continue
		}
		if !errors.Is(err, pebble.ErrNotFound) {
			return false, err
		}
	}
	if published {
		return true, nil
	}
	if routeErr != nil {
		return false, routeErr
	}
	if fact == nil || fact.RootRef != m.RootRef || fact.FinalizedBlock == (common.Hash{}) || len(fact.Proof) == 0 || fact.Reason == "" {
		return false, errors.New("incomplete authenticated route retirement")
	}
	_, c, err := ledger.Get(stageVisibilityKey(m))
	if err == nil {
		_ = c.Close()
		return false, errors.New("unresolved earlier RootRef write")
	}
	if !errors.Is(err, pebble.ErrNotFound) {
		return false, err
	}
	return false, &superseded{Fact: *fact, Domain: domain}
}

// authorize returns historicalOnly for a previously exposed reference whose
// current route cannot approve a first publication. In that case a route error
// is reported after restoring history. All other errors stop public writes.
func (f FrozenEvidence) authorize(ctx context.Context, ref []byte, ledger *pebble.DB, stores [2]Store, check RouteCheck) (historicalOnly bool, err error) {
	if check == nil {
		return false, errors.New("publication requires approved route revalidation")
	}
	fact, routeErr := check(ctx, f)
	if errors.Is(routeErr, l1source.ErrFinalityConflict) || (fact == nil && routeErr == nil) {
		return false, routeErr
	}
	published, err := reconcileRoute(ctx, f.Manifest, common.Hash(f.Root[:32]), ref, ledger, stores, fact, routeErr)
	if err != nil {
		return false, err
	}
	return published, routeErr
}

func publishReference(ctx context.Context, f FrozenEvidence, ref []byte, ledger *pebble.DB, stores [2]Store, repair bool, check RouteCheck) error {
	historicalOnly, routeErr := f.authorize(ctx, ref, ledger, stores, check)
	if !historicalOnly && routeErr != nil {
		return routeErr
	}
	m := f.Manifest
	if err := ledger.Set(stageVisibilityKey(m), m.RootRef[:], pebble.Sync); err != nil {
		return err
	}
	key := fmt.Sprintf(rootRefObjectPath, m.RootRef)
	for _, store := range stores {
		if err := store.Immutable(ctx, key, ref); err != nil {
			return err
		}
		if err := ledger.Set(confirmedKey(m), m.RootRef[:], pebble.Sync); err != nil {
			return err
		}
	}
	if err := discoverReplicas(ctx, stores, m, repair || historicalOnly, !historicalOnly); err != nil {
		return err
	}
	if repair {
		return nil
	}
	return routeErr
}
func confirmedKey(m Manifest) []byte { return []byte("public-root/" + m.RootRef.Hex()) }
