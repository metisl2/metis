package noderun

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const l1PollInterval = 3 * time.Second

func (s *service) configureL1References(cfg MemberConfig, dir string) error {
	if cfg.L1References == "" {
		return nil
	}
	path := cfg.L1References
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	validator, sequencer, err := l1source.ReadReferences(path)
	if err != nil {
		return err
	}
	s.l1Primary, s.l1Independent = validator, sequencer
	if cfg.Role == ValidatorRole || cfg.Role == ObserverRole || cfg.Role == GatewayRole {
		s.l1Primary, s.l1Independent = sequencer, validator
	}
	return nil
}

func (s *service) startL1Settlement(ctx context.Context, dir string) error {
	if s.retention.SettlementRoute == "" || s.node.History().Halted() {
		return nil
	}
	path := func(name string) string {
		if name != "" && !filepath.IsAbs(name) {
			return filepath.Join(dir, name)
		}
		return name
	}
	s.retention.SettlementRoute = path(s.retention.SettlementRoute)
	s.retention.FinalityEvidence = path(s.retention.FinalityEvidence)
	for i := range s.retention.SignatureArchives {
		s.retention.SignatureArchives[i].Root = path(s.retention.SignatureArchives[i].Root)
	}
	openHistory := func() (*node.History, func()) {
		_ = s.stateGeneration.Acquire(context.Background(), 1)
		return s.node.History(), func() { s.stateGeneration.Release(1) }
	}
	syncer, err := l1sync.Open(dir, s.retention.SettlementRoute, s.retention.FinalityEvidence, s.image, s.node, s.l1Archive, openHistory, s.l1Primary, s.l1Independent)
	if err != nil {
		return err
	}
	s.settlement = syncer
	s.workers.Go(func() { s.pollL1Settlement(ctx, "settlement", syncer.PollSettlement) })
	s.workers.Go(func() { s.pollL1Settlement(ctx, "safe settlement", syncer.PollSafe) })
	s.workers.Go(func() { s.pollL1Settlement(ctx, "DA publication", syncer.PollDA) })
	return nil
}

func (s *service) pollL1Settlement(ctx context.Context, name string, poll func(context.Context) error) {
	ticker := time.NewTicker(l1PollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil && !s.node.History().Halted() {
		err := poll(ctx)
		if err != nil && !errors.Is(err, l1source.ErrReferencePending) && ctx.Err() == nil {
			telemetry.Log(ctx, slog.LevelWarn, "L1 settlement synchronization failed", "operation", name, "error", err)
		}
		if s.node.History().Halted() {
			s.mu.Lock()
			s.host.Update(s.node.RouteAuthority())
			s.mu.Unlock()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type offeredL1Witness struct {
	auction, parent, target common.Hash
	deadline                uint64
}

func (s *service) startL1Collection(ctx context.Context) error {
	if s.l1Archive == nil {
		if s.l1Primary.ExecutionURL == "" {
			return nil
		}
		s.l1Archive = s.node.L1CollectionArchive()
		s.l1Retention = l1source.DefaultRetention
	}
	if s.signer != nil {
		if err := s.l1Archive.ReconcilePins(s.node.Head().H, s.l1SigningIntent); err != nil {
			return err
		}
	}
	if proof, err := s.l1Archive.Conflict(); err != nil {
		return err
	} else if proof != nil {
		_ = s.node.HaltL1Source(proof)
		s.host.Update(s.node.RouteAuthority())
		return nil
	}
	if s.l1Primary.ExecutionURL != "" {
		s.collector = &l1source.Collector{
			Archive: s.l1Archive, Primary: s.l1Primary, Independent: s.l1Independent,
			Coverage: s.node.PublishedL1Coverage,
		}
	}
	if s.signer != nil {
		s.l1Wake = make(chan struct{}, 1)
		s.workers.Go(func() { s.maintainL1Candidates(ctx) })
	}
	s.workers.Go(func() { s.maintainL1Retention(ctx) })
	if s.collector != nil {
		s.workers.Go(func() { s.pollL1(ctx) })
	}
	return nil
}

func (s *service) maintainL1Candidates(ctx context.Context) {
	ticker := time.NewTicker(l1PollInterval)
	defer ticker.Stop()
	prepare := l1source.Collector{Archive: s.l1Archive}
	if s.collector != nil {
		prepare.Primary = s.collector.Primary
	}
	prepare.OnPrepared = func(anchor l1source.Anchor, firstVerified time.Time, size int) {
		telemetry.Log(ctx, slog.LevelInfo, "L1 publication witness prepared",
			"beacon_slot", anchor.BeaconSlot, "execution_number", anchor.Number,
			"age_seconds", time.Since(firstVerified).Seconds(), "bytes", size)
	}
	for ctx.Err() == nil {
		s.mu.Lock()
		parent, root := s.node.PublishedL1Anchor()
		halted := s.node.Halted()
		s.mu.Unlock()
		if halted {
			return
		}
		started := time.Now()
		err := prepare.Prepare(ctx, parent, root, s.image.AnchorRoot, storage.ReplaySourceLimit)
		if s.handleL1WorkerError(ctx, "prepare", err) {
			return
		}
		telemetry.Log(ctx, slog.LevelDebug, "L1 source preparation finished", "duration_seconds", time.Since(started).Seconds(), "result", telemetry.Result(err))
		select {
		case <-ctx.Done():
			return
		case <-s.l1Wake:
		case <-ticker.C:
		}
	}
}

func (s *service) maintainL1Retention(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		s.mu.Lock()
		_, root := s.node.PublishedL1Anchor()
		height, halted := s.node.Head().H, s.node.Halted()
		s.mu.Unlock()
		if halted {
			return
		}
		s.pruneL1(ctx, time.Now(), height, root)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *service) pruneL1(ctx context.Context, now time.Time, height uint64, root common.Hash) {
	if err := s.l1Archive.Prune(now, s.l1Retention, height, root); err != nil {
		telemetry.Log(ctx, slog.LevelWarn, "L1 source pruning failed", "error", err)
	} else if size, err := s.l1Archive.Size(); err == nil {
		telemetry.Log(ctx, slog.LevelInfo, "L1 rolling archive measured", "bytes", size)
	}
}

func (s *service) pollL1(ctx context.Context) {
	ticker := time.NewTicker(l1PollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		started := time.Now()
		advanced, err := s.collector.Poll(ctx)
		if s.handleL1WorkerError(ctx, "collect", err) {
			return
		}
		if advanced && err == nil {
			if tip, _, err := s.l1Archive.Tip(); err == nil {
				telemetry.Log(ctx, slog.LevelInfo, "finalized L1 source committed", "beacon_slot", tip.BeaconSlot,
					"execution_number", tip.Number, "duration_seconds", time.Since(started).Seconds())
			}
			select {
			case s.l1Wake <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *service) handleL1WorkerError(ctx context.Context, operation string, err error) (halted bool) {
	if errors.Is(err, l1source.ErrFinalityConflict) {
		if proof, readErr := s.l1Archive.Conflict(); readErr == nil && proof != nil {
			s.mu.Lock()
			err = errors.Join(err, s.node.HaltL1Source(proof))
			s.host.Update(s.node.RouteAuthority())
			s.mu.Unlock()
			halted = true
		}
	}
	if err != nil && !errors.Is(err, l1source.ErrReferencePending) && ctx.Err() == nil {
		telemetry.Log(ctx, slog.LevelWarn, "L1 source synchronization failed", "operation", operation, "error", err)
	}
	return halted
}

// offeredWitness never takes the node coordinator, which the Validator owns
// throughout the auction while awaiting the Sequencer's Bid.
func (s *service) offeredWitness(id common.Hash) ([]byte, error) {
	o := s.l1Offer.Load()
	if o == nil || o.auction != id || o.parent == o.target || (wallClock{}).Now() > o.deadline {
		return nil, l1source.ErrCoverageMissing
	}
	if conflict, err := s.l1Archive.Conflict(); err != nil || conflict != nil {
		return nil, errors.Join(err, l1source.ErrFinalityConflict)
	}
	raw, ok, err := s.node.OfferedL1Witness(o.parent, o.target)
	if err == nil && !ok {
		err = l1source.ErrCoverageMissing
	}
	return raw, err
}

func (s *service) l1SigningIntent(height, attempt uint64) (bool, error) {
	if s.role == ValidatorRole {
		if attempt == 0 {
			body, _, err := s.signer.Intent(height, protocol.ResultSigning)
			return body != nil, err
		}
		active, err := s.signer.ActiveAttempt(height, protocol.FirstAttempt)
		if err != nil || attempt < active {
			return false, err
		}
		body, _, err := s.signer.Intent(height, protocol.OpenSigning, attempt)
		return body != nil, err
	}
	for _, err := range s.signer.BidIntentQuotes(height, attempt) {
		return err == nil, err
	}
	return false, nil
}
