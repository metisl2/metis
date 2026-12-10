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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

const requestTimeout = 20 * time.Second

func request(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return fn(ctx)
}

type Sync struct {
	route                route
	evidence             string
	authority            l1source.Authority
	primary, independent l1source.Reference
	source               *l1source.Archive
	node                 *node.Node
	openHistory          func() (*node.History, func())
	db                   *pebble.Database

	mu        sync.Mutex // serializes publication of the independent observations
	view      protocol.SettlementView
	finalized map[uint64]finalizedRecord // owned by PollSettlement after startup

	safe      l1Point
	safeLocal protocol.Head
	canonical l1Point // owned by PollSettlement
}

func Open(dir, routeFile, evidence string, image *genesis.Image, n *node.Node, source *l1source.Archive, pin *sync.RWMutex, primary, independent l1source.Reference) (*Sync, error) {
	r, err := readRoute(routeFile, image)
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
	openHistory := func() (*node.History, func()) {
		pin.RLock()
		return n.History(), pin.RUnlock
	}
	s := &Sync{
		route: r, evidence: evidence, authority: image.SourceAuthority(), primary: primary, independent: independent,
		source: source, node: n, openHistory: openHistory, db: db,
		view:      protocol.SettlementView{Network: r.Network, Instance: r.Instance, Genesis: image.Commitments.GenesisBlockID},
		finalized: make(map[uint64]finalizedRecord),
	}
	if err := s.restore(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return s, nil
}

func (s *Sync) Close() error { return s.db.Close() }

func (s *Sync) restore() error {
	const approval = "route"
	identity, err := json.Marshal(s.route.routeIdentity)
	if err != nil {
		return err
	}
	key := []byte(approval)
	has, err := s.db.Has(key)
	if err != nil {
		return err
	}
	if !has {
		if err := s.db.Put(key, identity); err != nil {
			return err
		}
		return s.db.SyncKeyValue()
	}
	got, err := s.db.Get(key)
	if err != nil {
		return err
	}
	var approved routeIdentity
	if err := json.Unmarshal(got, &approved); err != nil || approved != s.route.routeIdentity {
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
		record, err := s.restoreFinalizedRecord(iter.Value())
		if err != nil {
			return err
		}
		s.finalized[record.Range.Head.H] = record
	}
	if err := iter.Error(); err != nil {
		return err
	}
	return s.publishFinalized()
}

// Reopen the authenticated Accepted evidence for stored rows predating the BatchID field.
func (s *Sync) restoreFinalizedRecord(raw []byte) (finalizedRecord, error) {
	var record finalizedRecord
	if err := json.Unmarshal(raw, &record); err != nil || record.Range.BatchID != (common.Hash{}) {
		return record, err
	}
	ref := record.Range
	data, err := s.db.Get(finalityProofKey(ref.ID, ref.RegisteredID))
	if err != nil {
		return record, err
	}
	var proof finalityProof
	if err := json.Unmarshal(data, &proof); err != nil {
		return record, err
	}
	anchor, err := proof.Metadata.Anchor(ref.RegisteredID, s.authority.GloasEpoch, s.authority.Preset)
	if err != nil {
		return record, err
	}
	accepted, err := anchor.VerifyAccepted(s.route.AcceptedRoute, ref.ID, proof.Accepted)
	if err != nil {
		return record, err
	}
	if accepted.Head != ref.Head || ref.Outbox == nil || accepted.Outbox != *ref.Outbox {
		return record, errors.New("retained finalized opening differs from indexed anchor")
	}
	record.Range.BatchID = accepted.BatchID
	return record, nil
}

func (s *Sync) publish(update func(*protocol.SettlementView)) error {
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

func openExecution(ctx context.Context, r l1source.Reference) (*ethclient.Client, error) {
	var el *ethclient.Client
	err := request(ctx, func(ctx context.Context) error {
		var err error
		el, err = ethclient.DialContext(ctx, r.ExecutionURL)
		return err
	})
	return el, err
}
