// Package l1sync derives the local node's settlement view from its CL/EL sources
// and the records already installed by the common L2 verifier.
package l1sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

type settlementNode interface {
	History() *node.History
	PublishSettlement(protocol.SettlementFacts) error
	HaltSettlement([]byte) error
}

type Sync struct {
	route                publication.Route
	evidence             string
	authority            l1source.Authority
	primary, independent l1source.Reference
	source               *l1source.Archive
	node                 settlementNode
	openHistory          func() (*node.History, func())
	db                   *pebble.Database

	mu   sync.Mutex // serializes publication of the independent observations
	view protocol.SettlementFacts

	// PollSettlement owns both after startup. Published slices are immutable.
	finalized map[uint64]finalizedRecord
	ordered   []protocol.FinalizedRange

	safe      publication.Point
	safeLocal protocol.Head
	canonical publication.Point // owned by PollSettlement
	da        daTracker         // owned by PollDA after startup
}

func Open(dir, routeFile, evidence string, image *genesis.Image, n *node.Node, source *l1source.Archive, openHistory func() (*node.History, func()), primary, independent l1source.Reference) (*Sync, error) {
	r, err := publication.ReadRoute(routeFile, image)
	if err != nil {
		return nil, err
	}
	current, err := n.History().SettlementView()
	if err != nil {
		return nil, err
	}
	if current.Instance != (common.Hash{}) && current.Instance != r.Instance {
		return nil, errors.New("settlement route differs from installed snapshot")
	}
	db, err := pebble.New(filepath.Join(dir, "l1-settlement"), 16, 16, "", false)
	if err != nil {
		return nil, err
	}
	s := &Sync{
		route: r, evidence: evidence, authority: image.SourceAuthority(), primary: primary, independent: independent,
		source: source, node: n, openHistory: openHistory, db: db,
		view:      protocol.SettlementFacts{Network: r.Network, Instance: r.Instance, Genesis: image.Commitments.GenesisBlockID},
		finalized: make(map[uint64]finalizedRecord),
	}
	if err := s.restore(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	// Index rows are only locators until their exact L1 openings have
	// been reauthenticated. Never publish a partial or corrupt prefix.
	for height, record := range s.finalized {
		opening, err := s.opening(record.Range)
		if err == nil {
			_, err = opening.CheckRecord(image, r.Instance, record.Range)
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("finalized H%d: %w", height, err), db.Close())
		}
		if record.BeaconSlot != opening.Index.Registration.Slot || record.Registration != point(opening.Index.Finality.Header) {
			return nil, errors.Join(errors.New("inconsistent finalized registration index"), db.Close())
		}
	}
	if err := s.publishFinalized(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	n.SetFinalitySource(s.opening)
	s.da.schedule = image.Schedule
	if err := s.publish(func(v *protocol.SettlementFacts) { v.DATracking = true }); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := s.restoreDA(); err != nil {
		s.da.failure(context.Background(), daIndexError, err)
	}
	return s, nil
}

func (s *Sync) Close() error { return s.db.Close() }

func (s *Sync) restore() error {
	const approval = "route"
	// Finalized rows are published before the first L1 poll. Even with the
	// same Genesis and Registry route, a changed Beacon preset would
	// reinterpret earlier registrations. Pin the approved H1 rules here.
	// Independently approved later versions do not change those rules.
	type indexIdentity struct {
		settlementview.Identity
		SlotsPerEpoch uint64
	}
	want := indexIdentity{s.route.Identity, s.authority.Preset.SlotsPerEpoch()}
	key := []byte(approval)
	has, err := s.db.Has(key)
	if err != nil {
		return err
	}
	if !has {
		identity, err := json.Marshal(want)
		if err != nil {
			return err
		}
		if err := s.db.Put(key, identity); err != nil {
			return err
		}
		return s.db.SyncKeyValue()
	}
	got, err := s.db.Get(key)
	if err != nil {
		return err
	}
	var approved indexIdentity
	if err := json.Unmarshal(got, &approved); err != nil || approved != want {
		return errors.New("settlement index belongs to a different approved route")
	}
	conflictKey := []byte(finalityConflictKey)
	conflict, err := s.db.Has(conflictKey)
	if err != nil {
		return err
	}
	if conflict {
		evidence, err := s.db.Get(conflictKey)
		if err != nil {
			return err
		}
		return s.node.HaltSettlement(evidence)
	}
	iter := s.db.NewIterator([]byte(finalizedKeyPrefix), nil)
	defer iter.Release()
	for iter.Next() {
		var record finalizedRecord
		if err := json.Unmarshal(iter.Value(), &record); err != nil {
			return err
		}
		if _, ok := s.route.Rules.Versions[record.Range.HistoryVersion]; !ok {
			return errors.New("unsupported history version in settlement index")
		}
		// A singleton also stores a list commitment. No individual BatchID
		// can serve as the authenticated settlement identity here.
		if record.Range.BatchCommitment == (common.Hash{}) {
			return errors.New("missing Batch commitment in settlement index")
		}
		s.indexFinalized(record)
	}
	if err := iter.Error(); err != nil {
		return err
	}
	return nil
}

func (s *Sync) publish(update func(*protocol.SettlementFacts)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.view
	update(&current)
	if err := s.node.PublishSettlement(current); err != nil {
		return err
	}
	s.view = current
	return nil
}

func (s *Sync) finalizedAnchor() (l1source.Anchor, error) {
	if s.node.History().Halted() {
		return l1source.Anchor{}, errors.New("node has halted")
	}
	tip, ok, err := s.source.Tip()
	if err != nil {
		return tip, err
	}
	if !ok {
		return tip, fmt.Errorf("%w: no authenticated L1 finalized observation", l1source.ErrReferencePending)
	}
	return tip, nil
}
