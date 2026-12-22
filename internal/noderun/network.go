package noderun

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
	"golang.org/x/sync/semaphore"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"

	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/internal/proofverify"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

type wallClock struct{}

func (wallClock) Now() uint64 { return uint64(time.Now().Unix()) } // #nosec G115 -- current Unix time is positive
// Protocol deadlines include the entire named Unix second.
func (wallClock) EndOfSecond(at uint64) time.Time {
	return time.Unix(int64(at), 0).Add(time.Second) // #nosec G115 -- live signing windows derive from the local clock.
}

func (wallClock) WaitUntil(ctx context.Context, at uint64) error {
	t := time.NewTimer(time.Until(time.Unix(int64(at), 0))) // #nosec G115 -- signing windows are derived from the local clock
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return ctx.Err()
	}
}

// A single pending hint is enough. Each consumer rereads its source of truth.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

type service struct {
	routes                 p2p.AuctionRoutes
	syncer                 syncCoordinator
	links                  gatewayMaintenance
	role                   Role
	prices                 consensus.PoolBidPrices
	updates                []uint64
	signatureMaintenance   sync.Mutex
	lastSignatureDiskDelta int64
	lastSignerDiskDelta    int64
	lastSignatureAudit     time.Time
	rangeDownload          sync.Mutex
	proofVerifier          protocol.SignatureProofVerifier
	proofConfig            proofverify.SignatureRoutes
	dataDir                string
	l1Archive              *l1source.Archive
	collector              *l1source.Collector
	settlement             *l1sync.Sync
	l1Primary              l1source.Reference
	l1Independent          l1source.Reference
	l1Retention            time.Duration
	l1Wake                 chan struct{}
	l1Offer                atomic.Pointer[offeredL1Witness]
	roleRoute              atomic.Pointer[protocol.SignedRoute]
	lastSyncState          string
	metrics                *telemetry.Node
	statusMu               sync.RWMutex // short snapshot copies only, independent of the node coordinator
	ranges                 metisnode.HistoryRanges
	rangesAtH              uint64
	stateScheme            string
	syncMode               string
	progressAt             time.Time
	production             productionStatus
	stateGeneration        *semaphore.Weighted // pins the rotating state stores until RPC readers finish
	observer               bool
	retention              historySettings
	historyStatus          historyProgress
	historyWake            chan struct{}
	signatureWake          chan struct{}
	progress               syncProgress
	image                  *genesis.Image
	archives               []peer.ID
	pruning                atomic.Bool
	auctionOut             p2p.AuctionPublisher
	active                 p2p.AuctionStore
	stopping               bool
	mesh                   *p2p.PublicMesh
	keyRevealEvents        chan protocol.KeyRevealCommitment
	workers                sync.WaitGroup
	events                 chan common.Hash
	headers                chan protocol.SignedHeader
	headerWake             chan struct{}
	inventoryWake          chan struct{}
	evidence               publicEvidence
	mu                     *sync.Mutex
	node                   *metisnode.Node
	host                   *p2p.Host
	signer                 *rolesigner.Signer
	signerJournal          string
	roleKey                signing.Key
	pool                   *txpool.Pool
	gateways               []peer.AddrInfo
	history                *p2p.HistoryServer
	index                  uint64
}

// finishInstall runs before releasing the coordinator. A replay can cover an
// already installed height, or publish a prefix before reporting an error.
// Route revocation must also be visible on a halt with no height change.
func (s *service) finishInstall(before uint64, err error) {
	after := s.node.Head().H
	if err == nil || after > before || s.node.Halted() || errors.Is(err, consensus.ErrSafetyHalt) {
		s.host.Update(s.node.RouteAuthority())
	}
	if err == nil || after > before {
		s.active.Installed(after)
	}
	if after > before {
		s.signalHistory()
	}
}

func (s *service) install(ctx context.Context, b storage.SignedReplay, matches func(protocol.ResultHeader) bool) error {
	return s.installReceived(ctx, b, matches, p2p.PublicationArrival{})
}

func (s *service) installReceived(ctx context.Context, b storage.SignedReplay, matches func(protocol.ResultHeader) bool, arrival p2p.PublicationArrival) error {
	before := s.node.Head().H
	observed, err := s.active.Observed(before + 1)
	if err != nil {
		return err
	}
	var first time.Time
	var retain func(protocol.SignedHeader) error
	if !arrival.Received.IsZero() && s.headers != nil {
		retain = func(h protocol.SignedHeader) error {
			var err error
			first, err = s.retainLiveHeader(h, arrival.FirstReceipt)
			return err
		}
	}
	signed, err := s.node.ReplaySigned(ctx, b, matches, s.signer, observed, retain)
	s.finishInstall(before, err)
	if errors.Is(err, metisnode.ErrInvalidSignedReplay) {
		return p2p.ErrInvalidBundle
	}
	if err != nil {
		return err
	}
	// History may already have installed this height before the publication.
	if retain != nil && signed.Header.Height == s.node.Head().H {
		if err := s.checkLiveHeader(signed, first); err != nil {
			if errors.Is(err, consensus.ErrReceiptTime) {
				return nil
			}
			return err
		}
		select {
		case s.headers <- signed:
		default:
			if s.metrics != nil {
				s.metrics.DroppedHeaders.WithLabelValues().Inc()
			}
		}
	}
	return nil
}

func (s *service) verifyValidator(id peer.ID, route protocol.SignedRoute) error {
	return s.node.RouteAuthority().VerifyValidator(route, []byte(id), wallClock{}.Now())
}
func (s *service) serveArchiveHistory() {
	if s.retention.Mode == HistoryArchive && s.dataDir != "" {
		s.host.ServeRecoverySnapshots(s.readRecoverySnapshot)
	}
	s.history = s.host.ServeHistoryParts(func(height, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.node.ExportReplayPart(height, part)
	})
	s.history.ServeSignedReplay(func(h uint64) (storage.SignedReplay, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.node.ExportSignedReplay(h)
	})
	s.host.ServeFinalizedManifests(s.finalizedManifest)
	s.history.ServeSignatureEvidence(func(h uint64) (*protocol.ProofArtifact, error) { return s.node.History().SignatureEvidence(h) }, func(h uint64) (protocol.HistoryEvidenceRange, protocol.HistoryEvidenceRange, error) {
		return s.node.History().EvidenceCoverage(h)
	})
	s.history.ServeReplayRecords(func() p2p.CanonicalReplaySource {
		return s.node.History().Records()
	})
}

func (s *service) handlers(ctx context.Context, gateway bool) {
	if gateway || s.observer {
		s.serveArchiveHistory()
	}
	if gateway {
		if s.retention.Mode == HistoryFull && len(s.archives) == 2 {
			s.host.ServeArchiveWitnessRelay(ctx, s.verifiedWitnessArchives, func(ctx context.Context, id peer.ID) error {
				return s.mesh.ConnectArchive(ctx, s.host, id)
			})
		}
		s.host.ServeRecovery(s.recoverDecision)
		s.host.ServePublication(ctx, s.mesh, func(ctx context.Context, p peer.ID, msg *p2p.ReplayPublication, arrival p2p.PublicationArrival) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.verifyValidator(p, msg.Route); err != nil {
				return err
			}
			return s.installReceived(ctx, msg.Replay, nil, arrival)
		})
	} else if s.observer {
		return
	} else if s.role == ValidatorRole {
		s.active.Serve(s.host)
		if s.l1Archive != nil {
			s.host.ServeL1Witness(ctx, s.offeredWitness)
		}
	} else {
		s.host.ServeBids(ctx, s.receiveOpen, s.sendBidUpdates)
		s.host.ServeSelections(ctx, func(ctx context.Context, id peer.ID, route protocol.SignedRoute, packet *p2p.SelectionPacket) (<-chan []byte, error) {
			input, err := s.receiveSelection(ctx, id, route, packet)
			if err != nil {
				return nil, err
			}
			out := make(chan []byte, 1)
			out <- input
			return out, nil
		})
	}
}

// Dedicated gateways pull from their configured peers without a public mesh.
func (s *service) startGatewayHistory(ctx context.Context, peers []peer.AddrInfo) {
	if len(peers) == 0 {
		s.setProgress(syncProgress{State: "receiving_publications", Reason: "no pull seeds configured"})
		return
	}
	s.workers.Go(func() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		s.workers.Go(func() { s.maintainSeeds(ctx, peers, p2p.ArchiveLookupTimeout) })
		q := s.schedule()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for ctx.Err() == nil {
			progress := syncProgress{State: waitingSource, Reason: "no connected history seed"}
			for _, source := range peers {
				paths := s.host.ProgressPaths(source.ID)
				if len(paths) == 0 {
					delete(q.attempts, source.ID)
					continue
				}
				err := s.syncAdmitted(ctx, source, false, q, paths)
				if errors.Is(err, consensus.ErrSafetyHalt) {
					return
				}
				progress.recordSource(source.ID, err)
			}
			s.setProgress(progress)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-s.host.Progress():
			case <-q.retry():
			}
		}
	})
}

func (s *service) syncTarget(ctx context.Context, g peer.AddrInfo, remote protocol.Head, destination *p2p.PublicationProgress) error {
	return s.reconcile(ctx, g, remote, destination, false)
}

func (s *service) reconcile(ctx context.Context, g peer.AddrInfo, remote protocol.Head, destination *p2p.PublicationProgress, urgent bool) (retErr error) {
	ctx, end := telemetry.Start(ctx, "node", "sync")
	defer func() {
		end(telemetry.Result(retErr))
		if s.metrics != nil && retErr != nil && !errors.Is(retErr, context.Canceled) && !errors.Is(retErr, errSyncing) {
			s.metrics.Failures.WithLabelValues(syncFailure(retErr, len(s.host.Network().ConnsToPeer(g.ID)) != 0)).Inc()
		}
	}()

	for {
		parent := s.commonHead()
		if parent.H >= remote.H {
			return s.historyStep(ctx, g, remote, destination)
		}
		err := s.pullStep(ctx, g.ID, parent, urgent, func(work context.Context) error {
			return s.historyStep(work, g, remote, nil)
		})
		if err != nil {
			if errors.Is(err, errSyncing) && s.resumeGap(ctx, g.ID, remote, urgent) {
				continue
			}
			return err
		}
		if !urgent && s.commonHead().H < remote.H {
			if latest, path := s.host.CachedProgress(g.ID); path == "" || latest != remote {
				return errSyncing
			}
		}
		destination = nil
	}
}

// A failed emergency switch can leave the original gap open. Resume
// under a new token only if the background source still claims it.
func (s *service) resumeGap(ctx context.Context, id peer.ID, remote protocol.Head, urgent bool) bool {
	if s.commonHead().H >= remote.H {
		return true
	}
	if urgent || ctx.Err() != nil {
		return false
	}
	latest, path := s.host.CachedProgress(id)
	return path != "" && latest == remote
}

func (s *service) historyStep(ctx context.Context, g peer.AddrInfo, remote protocol.Head, destination *p2p.PublicationProgress) error {
	var publication func(uint64) (p2p.ReplayPublication, error)
	if destination != nil {
		publication = func(height uint64) (p2p.ReplayPublication, error) {
			return s.historyPublication(ctx, height)
		}
	}
	tryRange := func(height uint64) (bool, error) {
		if len(s.node.History().FinalizedCandidates(height)) > 0 {
			if err := s.syncFinalizedRange(ctx, g.ID); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
				return err == nil, err
			}
		}
		if s.proofVerifier != nil {
			if err := s.syncSignatureRange(ctx, g.ID); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
				return err == nil, err
			}
		}
		return false, nil
	}
	return s.host.SyncHistory(ctx, g.ID, remote, s, tryRange, func(ctx context.Context, height uint64, b storage.SignedReplay) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.admitStep(ctx, height); err != nil {
			return err
		}
		before := s.node.Head().H
		if err := s.install(ctx, b, func(header protocol.ResultHeader) bool { return header.Height == height }); err != nil {
			return err
		}
		if height > before {
			s.setProgress(syncProgress{State: syncingHistory, Source: g.ID})
		}
		return nil
	}, destination, publication)
}

func (s *service) Head() protocol.Head { return s.commonHead() }
func (s *service) InstalledHeadAt(height uint64) (protocol.Head, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node.Records().InstalledHeadAt(height)
}

func (s *service) BlockIDAt(height uint64) (common.Hash, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node.Records().BlockIDAt(height)
}

func (s *service) historyPublication(ctx context.Context, height uint64) (p2p.ReplayPublication, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	replay, err := s.node.ExportSignedReplay(height)
	if err != nil {
		return p2p.ReplayPublication{}, err
	}
	route, err := consensus.SignPeerRecord(ctx, s.signer, s.node.RouteAuthority().Instance, protocol.ValidatorRoute(), []byte(s.host.ID()), wallClock{}.Now())
	return p2p.ReplayPublication{Route: route, Replay: replay}, err
}

// Prefer peers already advertising the parent. A missing announcement
// must not exclude a configured Gateway from emergency catch-up.
func (s *service) openSources(height uint64) []peer.AddrInfo {
	var ready, other []peer.AddrInfo
	for _, g := range s.gateways {
		if head, path := s.host.CachedProgress(g.ID); path != "" && head.H >= height {
			ready = append(ready, g)
		} else {
			other = append(other, g)
		}
	}
	return append(ready, other...)
}

func (s *service) catchUpOpen(ctx context.Context, parent protocol.Head) error {
	end, _ := ctx.Deadline()
	// Keep the last third for Open verification, building and returning the Bid.
	cutoff := end.Add(-time.Until(end) / 3)
	sources := s.openSources(parent.H)
	for i, g := range sources {
		left := time.Until(cutoff)
		if left <= 0 || ctx.Err() != nil {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, left/time.Duration(len(sources)-i))
		err := s.reconcile(attempt, g, parent, nil, true)
		cancel()
		if errors.Is(err, consensus.ErrSafetyHalt) {
			return err
		}
		if s.commonHead().H >= parent.H {
			return nil
		}
	}
	return p2p.ErrMissingHistory
}

func (s *service) receiveOpen(ctx context.Context, id peer.ID, route protocol.SignedRoute, o *protocol.SignedOpen) (protocol.SignedBid, error) {
	ctx, cancel := context.WithDeadline(ctx, (wallClock{}).EndOfSecond(o.Open.BidDeadline))
	defer cancel()
	if s.commonHead().H < o.Open.Parent.H {
		if err := s.catchUpOpen(ctx, o.Open.Parent); err != nil {
			return protocol.SignedBid{}, err
		}
	}
	s.mu.Lock()
	if o.Open.Height <= s.node.Head().H {
		defer s.mu.Unlock()
		return protocol.SignedBid{}, s.receiveInstalledAuction(id, route, protocol.PublicAuction{Open: o.Open, OpenSignature: o.Signature})
	}
	if err := s.verifyValidator(id, route); err != nil {
		s.mu.Unlock()
		return protocol.SignedBid{}, err
	}
	if err := s.node.ObserveSignedOpen(o); err != nil {
		s.mu.Unlock()
		return protocol.SignedBid{}, err
	}
	round, err := o.Open.AuctionID()
	if err == nil {
		err = s.host.AcceptOpen(ctx, round, wallClock{}.EndOfSecond(o.Open.BidDeadline))
	}
	if err != nil {
		s.mu.Unlock()
		return protocol.SignedBid{}, err
	}
	s.metrics.ObserveOpen(o.Open)
	if (wallClock{}).Now() > o.Open.BidDeadline {
		s.mu.Unlock()
		return protocol.SignedBid{}, errors.New("bid window elapsed")
	}

	parent, parentRoot := s.node.PublishedL1Anchor()
	if s.l1Archive != nil && o.Open.PublicationPlan != parentRoot {
		s.mu.Unlock()
		if err := s.ensureOpenWitness(ctx, id, o, parent, parentRoot); err != nil {
			return protocol.SignedBid{}, err
		}
		s.mu.Lock()
		if err := s.verifyValidator(id, route); err != nil {
			s.mu.Unlock()
			return protocol.SignedBid{}, err
		}
		if err := s.node.VerifyOpenEnvelope(o); err != nil {
			s.mu.Unlock()
			return protocol.SignedBid{}, err
		}
	}
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return protocol.SignedBid{}, err
	}
	ctx, end := telemetry.Start(ctx, "auction", "bid")
	bid, err := s.node.BuildPoolBid(ctx, wallClock{}, s.signer, s.pool, o.Open, o.Signature, s.index, s.prices)
	if err == nil {
		s.reportDuty(s.node.Head(), "bid", "bid_pending", "")
	}
	if err != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || (wallClock{}).Now() > o.Open.BidDeadline) {
		end("timeout")
		telemetry.Log(ctx, slog.LevelWarn, "bid build timeout", "height", o.Open.Height, "attempt", o.Open.Attempt)
	} else {
		end(telemetry.Result(err))
	}
	return bid, err
}

func (s *service) sendBidUpdates(ctx context.Context, validator peer.ID, open protocol.SignedOpen, prior protocol.SignedBid) {
	if len(s.updates) == 0 {
		return
	}
	ctx, cancel := context.WithDeadline(ctx, (wallClock{}).EndOfSecond(open.Open.BidDeadline))
	defer cancel()
	for _, amount := range s.updates {
		if amount <= prior.Bid.Amount {
			continue
		}
		route := s.roleRoute.Load()
		if route == nil || ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		bid, err := s.node.RaisePoolBid(ctx, wallClock{}, s.signer, open, prior, amount, s.prices)
		s.mu.Unlock()
		if err == nil {
			err = s.host.SendBidUpdate(ctx, s.gateways, validator, *route, bid)
		}
		if err != nil {
			telemetry.Log(ctx, slog.LevelWarn, "bid update stopped", "height", open.Open.Height, "attempt", open.Open.Attempt, "result", telemetry.Result(err))
			return
		}
		prior = bid
	}
}

func (s *service) ensureOpenWitness(ctx context.Context, id peer.ID, o *protocol.SignedOpen, parent l1source.Anchor, parentRoot common.Hash) error {
	started := time.Now()
	cached, err := s.node.HasL1Witness(parentRoot, o.Open.PublicationPlan)
	if err != nil {
		return err
	}
	if !cached {
		localRoute := s.roleRoute.Load()
		if localRoute == nil {
			return errors.New("sequencer has no active Core route")
		}
		auction, err := o.Open.AuctionID()
		if err != nil {
			return err
		}
		raw, err := s.host.FetchL1Witness(ctx, s.gateways, id, *localRoute, auction)
		if err != nil {
			return err
		}
		if err := s.l1Archive.AcceptWitness(parent, parentRoot, o.Open.PublicationPlan, raw, func(a l1source.Anchor) (common.Hash, error) { return s.image.UpdateRoot(o.Open.Context(), a) }, time.Now()); err != nil {
			if errors.Is(err, l1source.ErrFinalityConflict) {
				s.handleL1WorkerError(ctx, "receive witness", err)
			}
			return err
		}
	}
	telemetry.Log(ctx, slog.LevelInfo, "auction L1 witness ready", "local", cached, "duration_seconds", time.Since(started).Seconds(), "since_open_seconds", time.Since(time.Unix(int64(o.Open.OpenTime), 0)).Seconds()) // #nosec G115 -- verified Open uses the local auction time profile
	return nil
}

func (s *service) recoverDecision(id peer.ID, q protocol.RecoveryRequest) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.node.RecoveryRecord(q, []byte(id), wallClock{}.Now())
}

func (s *service) receiveInstalledAuction(id peer.ID, route protocol.SignedRoute, snapshot protocol.PublicAuction) error {
	if err := s.node.ObserveInstalledAuctionFrom(&snapshot, route, []byte(id), wallClock{}.Now()); err != nil {
		if errors.Is(err, consensus.ErrSafetyHalt) {
			s.host.Update(s.node.RouteAuthority())
		}
		return err
	}
	return consensus.ErrSupersededDelivery
}

func (s *service) receiveSelection(ctx context.Context, id peer.ID, route protocol.SignedRoute, selection *p2p.SelectionPacket) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if selection.Record.Open.Height <= s.node.Head().H {
		return nil, s.receiveInstalledAuction(id, route, selection.Record.PublicAuction(selection.Plan))
	}
	if err := s.verifyValidator(id, route); err != nil {
		return nil, err
	}
	_, end := telemetry.Start(ctx, "auction", "selection")
	candidate, err := s.node.SelectedInput(s.signer, &selection.Record, selection.Plan, s.index)
	if err == nil {
		stage := "delivering"
		if selection.Record.Recovery.RecoveryRound != 0 {
			stage = "delivering_recovery"
		}
		s.reportDuty(s.node.Head(), "bid", stage, "")
	}
	end(telemetry.Result(err))
	if s.metrics != nil {
		if errors.Is(err, consensus.ErrSupersededDelivery) {
			s.metrics.Recovery.WithLabelValues("stale_worker_rejected").Inc()
		}
		if err == nil {
			s.metrics.ObserveOpen(selection.Record.Open)
		}
		if err == nil && selection.Record.Recovery.RecoveryRound != 0 {
			s.metrics.Recovery.WithLabelValues("notice_delivered").Inc()
		}
	}
	if errors.Is(err, consensus.ErrSafetyHalt) {
		s.host.Update(s.node.RouteAuthority())
	}
	return candidate, err
}
