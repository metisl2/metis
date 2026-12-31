package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/proofverify"
	"github.com/metisl2/metis/internal/telemetry"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/txpool"
)

type Role string

const (
	ObserverRole  Role = "observer"
	GatewayRole   Role = "gateway"
	ValidatorRole Role = "validator"
	SequencerRole Role = "sequencer"
)

// MemberConfig describes a process assembled by a network launcher.
type MemberConfig struct {
	Config
	Role          Role
	Public        bool
	Gateways      []string
	OperatorIndex *uint64

	// FinalizedHistory supplies archived L1 history in order when network.json
	// supplies no live L1 references.
	FinalizedHistory []string
	Replay           *ArchiveReplay
}

// ArchiveReplay optionally installs a Validator's signed archive prefix before it starts.
type ArchiveReplay struct {
	Directory string
	Through   uint64
}

func RunMember(ctx context.Context, dir string, cfg MemberConfig, obs telemetry.Config) error {
	runtime, err := resolveRuntime(cfg)
	if err != nil {
		return err
	}
	img, err := genesis.BuildInstalled(cfg.Network, cfg.Artifacts)
	if err != nil {
		return err
	}
	return run(ctx, dir, runtime, obs, img)
}

// optionalReplayConfig reads the replay configuration of a network directory.
// A standalone observer runs from an image without one.
func optionalReplayConfig(network string, img *genesis.Image) (*metisrpc.ReplayConfig, error) {
	if network == "" {
		return nil, nil
	}
	replay, err := readReplayConfig(network, img)
	if err != nil {
		return nil, err
	}
	return &replay, nil
}

func openSignatureVerifier(path string) (proofverify.SignatureRoutes, proofverify.Verifiers, error) {
	routes, err := jsonfile.Read[proofverify.SignatureRoutes](path)
	if err != nil {
		return nil, nil, err
	}
	verifiers, err := routes.Open()
	return routes, verifiers, err
}

func run(ctx context.Context, dir string, cfg *runtimeConfig, obs telemetry.Config, img *genesis.Image) error {
	metrics, err := telemetry.New(ctx, obs, string(cfg.Role), os.Stderr)
	if err != nil {
		return err
	}
	metrics.InstallProcessHooks()
	defer metrics.Close()
	ctx = metrics.Context(ctx)

	defer telemetry.Log(ctx, slog.LevelInfo, "node stopped")

	chain, err := openNodeImage(ctx, dir, img)
	if err != nil {
		return err
	}
	n := chain.node
	defer func() { _ = n.Close() }()

	// Only the RPC serves the network files.
	var replayConfig *metisrpc.ReplayConfig
	if cfg.rpc {
		if replayConfig, err = optionalReplayConfig(cfg.Network, img); err != nil {
			return err
		}
	}

	s := &service{
		dataDir: dir, metrics: metrics, liveChain: chain, image: img,
		role: cfg.Role, observer: cfg.Role == ObserverRole, syncMode: cfg.syncMode(),
		archives: cfg.archives, retention: cfg.retention, gateways: cfg.gateways,
		historyWake: make(chan struct{}, 1), signatureWake: make(chan struct{}, 1),
		replayConfig: replayConfig,
	}
	if cfg.SignatureVerifier != "" {
		var v proofverify.Verifiers
		s.proofConfig, v, err = openSignatureVerifier(cfg.SignatureVerifier)
		if err != nil {
			telemetry.Log(ctx, slog.LevelWarn, "signature verifier unavailable", "error", err)
		} else {
			s.proofVerifier = v
		}
	}
	if err := s.openHost(cfg, dir); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var closeListeners func()
	defer func() { s.shutdown(cancel, closeListeners) }()
	if err := s.configureL1References(cfg.MemberConfig, dir); err != nil {
		return err
	}
	if err := validateArchiveSources(s.archives, s.host.ID()); err != nil {
		return err
	}
	if err := s.openRole(ctx, cfg, dir, img); err != nil {
		return err
	}
	if s.pool != nil {
		s.pool.Telemetry = metrics
		s.workers.Go(func() { s.pool.MonitorCapacity(ctx) })
	}
	gateway := cfg.Role == GatewayRole
	if err = s.startExchange(ctx, cfg.exchange); err != nil {
		return err
	}
	if err := s.startL1Collection(ctx); err != nil {
		return err
	}
	if err := s.startL1Settlement(ctx, dir); err != nil {
		return err
	}
	s.handlers(ctx, gateway)
	if gateway && !cfg.Public {
		s.startGatewayHistory(ctx, cfg.exchange.seeds)
	}
	s.servePublicKeys(ctx, s.mesh != nil)
	s.workers.Go(func() { s.recoverReplayPublicKeys(ctx) })
	s.startKeyReveals(ctx, s.mesh != nil)
	closeListeners, err = s.serveNodeListeners(ctx, dir, cfg)
	if err != nil {
		return err
	}
	telemetry.Log(ctx, slog.LevelInfo, "node ready")
	s.workers.Go(func() { s.maintainHistory(ctx) })
	s.workers.Go(func() { s.maintainSignatureHistory(ctx) })
	s.signalHistory()
	if cfg.Role == ObserverRole {
		<-ctx.Done()
		return nil
	}
	return s.operate(ctx, gateway)
}

func (s *service) serveNodeListeners(ctx context.Context, dir string, cfg *runtimeConfig) (func(), error) {
	closeRPC := func() {}
	if cfg.rpc {
		var err error
		closeRPC, err = s.serveRPC(ctx, dir, cfg.RPC, cfg.keyReveal)
		if err != nil {
			return nil, err
		}
	}
	closeAdmin, err := s.serveAdmin(ctx, cfg.AdminPort)
	if err != nil {
		closeRPC()
		return nil, err
	}
	return func() { closeAdmin(); closeRPC() }, nil
}

func (s *service) openHost(cfg *runtimeConfig, dir string) error {
	key, err := networkKey(dir, false)
	if err != nil {
		return err
	}
	s.host, err = p2p.NewHost(key, s.node.RouteAuthority(), cfg.listen, cfg.tcpListen, cfg.gateways, cfg.Role == GatewayRole, cfg.announced...)
	if err == nil {
		s.host.SetTelemetry(s.metrics)
		s.host.ConfigureWitnessStore(filepath.Join(dir, "witness-transfer"), cfg.witnessBytes)
	}
	return err
}

func (s *service) bootstrap(ctx context.Context, sourceDir string, count uint64) error {
	return s.withWriter(func(w chainWriter) error {
		return w.replayDirectory(ctx, sourceDir, count)
	})
}

// The member's peer ID and role index are fixed for the lifetime of this service.
func (s *service) operatorRoute(ctx context.Context, auth consensus.RouteAuthority, previous protocol.SignedRoute, now uint64) (protocol.SignedRoute, error) {
	r := &previous.Record
	var identity protocol.RouteIdentity
	switch s.role {
	case ValidatorRole:
		identity = protocol.ValidatorRoute()
	case SequencerRole:
		identity = protocol.SequencerRoute(s.index)
	default:
		return protocol.SignedRoute{}, consensus.ErrRouteSignerUnauthorized
	}
	if r.Identity() == identity && r.Instance == auth.Instance && auth.AllowsRegisteredRoute(r, now) && now-r.Issued < protocol.RouteLifetimeSeconds/2 {
		return previous, nil
	}
	return auth.Sign(ctx, s.signer, identity, []byte(s.host.ID()), now)
}

func (s *service) operate(ctx context.Context, gateway bool) error {
	if gateway {
		return s.updateGateway(ctx)
	}
	var r protocol.SignedRoute
	s.startGateways(ctx)
	var production <-chan time.Time
	if s.role == ValidatorRole {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		production = tick.C
	}
	q := s.schedule()
	for ctx.Err() == nil {
		var auth consensus.RouteAuthority
		recoverErr := s.withWriter(func(w chainWriter) error {
			var err error
			if s.role == ValidatorRole {
				err = w.restoreResult(ctx)
			}
			auth = s.node.RouteAuthority()
			return err
		})
		if recoverErr != nil && ctx.Err() == nil {
			telemetry.Log(ctx, slog.LevelWarn, "result recovery failed", "result", telemetry.Result(recoverErr))
		}
		var err error
		r, err = s.operatorRoute(ctx, auth, r, wallClock{}.Now())
		if err != nil {
			if errors.Is(err, consensus.ErrRouteSignerUnauthorized) {
				s.roleRoute.Store(nil)
				s.reportGateways(ctx, auth.Head, 0, "inactive", "role not authorized at installed head")
				s.reconcileRetired(ctx, q)
			} else if ctx.Err() == nil {
				s.setProduction(auth.Head, "blocked", "route signing failed")
				telemetry.Log(ctx, slog.LevelWarn, "route signing failed", "result", telemetry.Result(err))
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		s.updateLinks(r)
		available := s.maintainGateways(ctx, q)
		if available && s.role == ValidatorRole {
			_ = s.produce(ctx, r, q)
		}
		select {
		case <-ctx.Done():
		case <-production:
		case <-time.After(time.Until(time.Unix(int64(r.Record.Issued+protocol.RouteLifetimeSeconds/2), 0))): // #nosec G115 -- local route clock
		case <-s.links.changed:
		case <-s.host.Progress():
		case <-q.retry():
		}
	}
	return nil
}
func (s *service) reconcileRetired(ctx context.Context, q *syncSchedule) {
	progress := syncProgress{State: waitingSource, Reason: "no connected gateway"}
	for _, g := range s.gateways {
		attempt, stop := context.WithTimeout(ctx, 3*time.Second)
		if s.host.Connect(attempt, g) == nil {
			err := s.scheduledSync(attempt, g, s.role == ValidatorRole, q)
			progress.recordSource(g.ID, err)
		}
		stop()
	}
	s.setProgress(progress)
}

func (s *service) produce(ctx context.Context, r protocol.SignedRoute, q *syncSchedule) (retErr error) {
	ctx, end := telemetry.Start(ctx, "node", "produce")
	defer func() { end(telemetry.Result(retErr)) }()
	// Gateway synchronization can install a new parent and change the roster.
	s.mu.Lock()
	auth, active := s.node.AuctionRoster(wallClock{}.Now())
	s.mu.Unlock()
	s.setProduction(auth.Head, "preparing_routes", "")
	started := time.Now()
	prepCtx, finish := telemetry.Start(ctx, "auction", "prepare")
	s.routes.Roster(auth.Sequencers)
	var prepare sync.WaitGroup
	var slowest time.Duration
	var timing sync.Mutex
	var offers []consensus.Offer
	for idx := range auth.Sequencers {
		circuit := p2p.AuctionCircuit{
			Host: s.host, Gateways: s.gateways, Target: idx, Route: r,
		}
		// Keep a direct path for recovery or a Jail expiry during L1 confirmation.
		// Bid discovers an unprepared route on demand.
		offers = append(offers, consensus.Offer{Index: idx, Direct: &circuit})
		if _, eligible := slices.BinarySearch(active, idx); !eligible {
			continue
		}
		prepare.Go(func() {
			start := time.Now()
			s.routes.Prepare(prepCtx, &circuit)
			elapsed := time.Since(start)
			timing.Lock()
			slowest = max(slowest, elapsed)
			timing.Unlock()
		})
	}
	prepare.Wait()
	finish(telemetry.Result(ctx.Err()))
	telemetry.Log(ctx, slog.LevelInfo, "auction prepared", "targets", len(active), "slowest_us", slowest.Microseconds(), "elapsed_us", time.Since(started).Microseconds())
	return s.withWriter(func(w chainWriter) (retErr error) {
		if s.node.Head() != auth.Head {
			s.setProduction(auth.Head, "blocked", "auction parent changed during route discovery")
			return errors.New("auction parent changed during route discovery")
		}
		s.setProduction(auth.Head, "checking_duties", "")
		defer s.l1Offer.Store(nil)
		height := s.node.Head().H + 1
		telemetry.Height(ctx, height)
		defer func() {
			if retErr != nil && !errors.Is(retErr, errSyncing) && ctx.Err() == nil {
				result := telemetry.Result(retErr)
				if errors.Is(retErr, rolesigner.ErrAttemptClosed) {
					result = "closed_without_selection"
				}
				s.reportDuty(auth.Head, s.pendingDuty(auth.Head), "blocked", result)
				telemetry.Log(ctx, slog.LevelWarn, "production failed", "height", height, "result", result)
			}
		}()
		err := w.produce(ctx, metisnode.Production{
			Offers: offers, Pool: s.pool,
			BeforeOpen:      func() error { return s.checkFreshOpen(q) },
			OnRecovery:      s.reportRecovery,
			OnPublicAuction: func(a protocol.PublicAuction) { s.offerAuction(a, r) },
		})
		if err != nil {
			return err
		}
		s.reportDuty(auth.Head, "", "installed", "")
		return nil
	})
}

func (w chainWriter) produce(ctx context.Context, auction metisnode.Production) error {
	s := w.service
	_, err := w.apply(func() error {
		raw, err := s.node.ProduceBlock(ctx, wallClock{}, s.signer, auction)
		if errors.Is(err, rolesigner.ErrAttemptClosed) && s.l1Archive != nil {
			return errors.Join(err, s.l1Archive.ReconcilePins(s.node.Head().H, s.l1SigningIntent))
		}
		if err != nil {
			return err
		}
		return s.node.Import(ctx, raw)
	})
	return err
}

// Called under the node coordinator before route discovery. Only a signed
// Result can be recovered locally. Other auction duties still need routes.
func (w chainWriter) restoreResult(ctx context.Context) error {
	s := w.service
	parent := s.node.Head()
	raw, resumeErr := s.node.ResumeSignedResult(ctx, s.signer)
	if resumeErr == nil && raw == nil {
		return nil
	}
	result, err := w.apply(func() error {
		if resumeErr != nil {
			return resumeErr
		}
		s.reportRecovery(protocol.ResultSigning)
		return s.node.Import(ctx, raw)
	})
	if err != nil {
		s.reportDuty(parent, s.pendingDuty(parent), "blocked", "signed result recovery failed")
		return err
	}
	if !result.advanced() {
		return nil
	}
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	s.production.LastRecoveredResultH, s.production.Duty = result.After.H, ""
	s.production.update(parent, "recovered_result", "")
	return nil
}

func (s *service) offerAuction(a protocol.PublicAuction, route protocol.SignedRoute) {
	if s.l1Archive != nil {
		_, parent := s.node.PublishedL1Anchor()
		if id, err := a.Open.AuctionID(); err == nil {
			s.l1Offer.Store(&offeredL1Witness{id, parent, a.Open.PublicationPlan, a.Open.BidDeadline})
		}
	}
	ref, err := p2p.AuctionReference(&a)
	if err != nil {
		return
	}
	if _, err = s.active.PutVerified(ref, &a); err != nil {
		return
	}
	_ = s.auctionOut.Publish(ref, &p2p.AuctionEnvelope{Route: route, Auction: a})
}

func (s *service) stopDownloads() {
	s.mu.Lock()
	s.stopping = true
	s.syncer.stop()
	s.mu.Unlock()
	// Workers re-enter the coordinator to authenticate overlaps and finish.
	s.syncer.workers.Wait()
}

// Stop new work and drain accepted requests and workers before releasing
// the shared pool and signer. Startup can fail before listeners are bound.
func (s *service) shutdown(cancel context.CancelFunc, closeListeners func()) {
	cancel()
	s.stopDownloads()
	if closeListeners != nil {
		closeListeners()
	}
	s.workers.Wait()
	if s.mesh != nil {
		_ = s.mesh.Routing.Close()
	}
	if s.settlement != nil {
		_ = s.settlement.Close()
	}
	s.routes.Close()
	_ = s.host.Close()
	if s.pool != nil {
		_ = s.pool.Close()
	}
	if s.signer != nil {
		_ = s.signer.Close()
	}
	s.roleKey = nil
}

var errMigrationGenesis = errors.New("install verified migration Genesis offline before startup")

// Only fresh networks can initialize their own stores on first startup.
func genesisInstalled(dir string, img *genesis.Image) (bool, error) {
	_, err := fs.Lstat(os.DirFS(dir), "genesis")
	if !errors.Is(err, os.ErrNotExist) {
		return err == nil, err
	}
	if img.Commitments.MigrationManifestHash != (common.Hash{}) {
		return false, errMigrationGenesis
	}
	return false, nil
}

func openNodeImage(ctx context.Context, dir string, img *genesis.Image) (*liveChain, error) {
	if err := metisnode.ResumeSnapshot(dir, img); err != nil {
		return nil, err
	}
	installed, err := genesisInstalled(dir, img)
	if err != nil {
		return nil, err
	}
	if !installed {
		if err := img.Install(dir); err != nil {
			return nil, err
		}
	}
	chain := &liveChain{stateGeneration: newStateGeneration()}
	n, err := chain.mu.Open(ctx, dir, img)
	if err != nil {
		return nil, err
	}
	chain.node = n
	return chain, nil
}

// readReplayConfig keeps the exact network files for metis_getReplayConfig.
// Provers consume authority.json and evidence.json as text, so the bytes are kept
// verbatim; commitments.json must still match the authenticated image.
func readReplayConfig(network string, img *genesis.Image) (metisrpc.ReplayConfig, error) {
	var c metisrpc.ReplayConfig

	for _, f := range []struct {
		name string
		dst  *hexutil.Bytes
	}{{"manifest.json", &c.Manifest}, {"authority.json", &c.Authority}, {"evidence.json", &c.Evidence}, {"commitments.json", &c.Commitments}} {
		raw, err := os.ReadFile(filepath.Join(network, f.name)) // #nosec G304 -- operator-selected network directory.
		if err != nil {
			return c, err
		}
		*f.dst = raw
	}

	var commitments genesis.Commitments
	if err := json.Unmarshal(c.Commitments, &commitments); err != nil {
		return c, err
	}
	if commitments != img.Commitments {
		return c, errors.New("commitments.json differs from the installed image")
	}
	return c, nil
}

func (s *service) updateGateway(ctx context.Context) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			s.mu.Lock()
			s.host.Update(s.node.RouteAuthority())
			s.mu.Unlock()
		}
	}
}

func (s *service) openRole(ctx context.Context, cfg *runtimeConfig, dir string, img *genesis.Image) error {
	var err error
	if cfg.signer {
		s.signer, err = s.openSigner(ctx, dir, cfg.Role, cfg.FinalizedHistory, img)
		if err != nil {
			return err
		}
	}
	if cfg.OperatorIndex != nil {
		s.index, s.prices, s.updates = *cfg.OperatorIndex, cfg.prices, cfg.Sequencer.BidUpdatesGwei
	}
	s.pool, err = txpool.NewConfigured(s.node.InstalledView, cfg.OperatorIndex, cfg.TxPool)
	if err != nil {
		return err
	}
	if cfg.Role == ValidatorRole && cfg.Replay != nil {
		return s.bootstrap(ctx, cfg.Replay.Directory, cfg.Replay.Through)
	}
	return nil
}
