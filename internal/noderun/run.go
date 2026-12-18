package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ma "github.com/multiformats/go-multiaddr"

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
	if (cfg.Role == SequencerRole) != (cfg.OperatorIndex != nil) {
		return errors.New("only sequencers must supply an explicit member index")
	}
	if len(cfg.Gateways) > 0 && (cfg.Role == GatewayRole || cfg.Role == ObserverRole) {
		return errors.New("only a hidden core can configure a Gateways allowlist")
	}
	switch cfg.Role {
	case ObserverRole:
		if !cfg.Public {
			return errors.New("observer requires public networking")
		}
		if err := cfg.validate(); err != nil {
			return err
		}
	case GatewayRole:
		if err := cfg.validateListeners(); err != nil {
			return err
		}
	case ValidatorRole, SequencerRole:
		if cfg.Listen != "" || cfg.Announce != "" || cfg.TCPListen != "" || cfg.TCPAnnounce != "" {
			return errors.New("hidden core cannot configure a listener or announce an address")
		}
	default:
		return errors.New("invalid node runtime role")
	}
	img, err := genesis.BuildInstalled(cfg.Network, cfg.Artifacts)
	if err != nil {
		return err
	}
	return run(ctx, dir, cfg, obs, img)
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

func run(ctx context.Context, dir string, cfg MemberConfig, obs telemetry.Config, img *genesis.Image) error {
	metrics, err := telemetry.New(ctx, obs, string(cfg.Role), os.Stderr)
	if err != nil {
		return err
	}
	metrics.InstallProcessHooks()
	defer metrics.Close()
	ctx = metrics.Context(ctx)

	defer telemetry.Log(ctx, slog.LevelInfo, "node stopped")

	archives, err := cfg.archiveIDs()
	if err != nil {
		return err
	}
	retention, err := cfg.retention()
	if err != nil {
		return err
	}
	n, err := openNodeImage(ctx, dir, img)
	if err != nil {
		return err
	}
	defer func() { _ = n.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	replayConfig, err := optionalReplayConfig(cfg.Network, img)
	if err != nil {
		return err
	}
	s := &service{dataDir: dir, metrics: metrics, node: n, mu: n.Coordinator(), role: cfg.Role, observer: cfg.Role == ObserverRole, archives: archives, image: img, retention: retention, replayConfig: replayConfig, historyWake: make(chan struct{}, 1), signatureWake: make(chan struct{}, 1)}
	if cfg.SignatureVerifier != "" {
		var v *proofverify.SignatureVerifier
		s.proofConfig, err = jsonfile.Read[proofverify.SignatureConfig](cfg.SignatureVerifier)
		if err == nil {
			v, err = proofverify.NewSignatureVerifier(s.proofConfig)
		}
		if err != nil {
			telemetry.Log(ctx, slog.LevelWarn, "signature verifier unavailable", "error", err)
		} else {
			s.proofVerifier = v
		}
	}
	if err := s.openHost(cfg, dir); err != nil {
		return err
	}
	defer s.close()
	if err := s.configureL1References(cfg, dir); err != nil {
		return err
	}
	if err := s.configureArchives(); err != nil {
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
	defer func() {
		if s.mesh != nil {
			_ = s.mesh.Routing.Close()
		}
	}()
	defer func() { cancel(); s.workers.Wait() }()
	if cfg.Public {
		if err = s.startPublic(ctx, cfg.Config); err != nil {
			return err
		}
	}
	if err := s.startL1Collection(ctx); err != nil {
		return err
	}
	if err := s.startL1Settlement(ctx, dir); err != nil {
		return err
	}
	s.handlers(ctx, gateway)
	if gateway && !cfg.Public {
		if err := s.startGatewayHistory(ctx, cfg.Seeds); err != nil {
			return err
		}
	}
	s.servePublicKeys(ctx, s.mesh != nil)
	s.workers.Go(func() { s.recoverReplayPublicKeys(ctx) })
	if cfg.Role != ValidatorRole {
		s.startKeyReveals(ctx, s.mesh != nil)
	}
	closeListeners, err := s.serveNodeListeners(ctx, dir, cfg.Config)
	if err != nil {
		return err
	}
	defer closeListeners()
	telemetry.Log(ctx, slog.LevelInfo, "node ready")
	var historyWorkers sync.WaitGroup
	historyWorkers.Go(func() { s.maintainHistory(ctx) })
	historyWorkers.Go(func() { s.maintainSignatureHistory(ctx) })
	s.signalHistory()
	defer func() { cancel(); historyWorkers.Wait() }()
	if cfg.Role == ObserverRole {
		<-ctx.Done()
		return nil
	}
	return s.operate(ctx, gateway)
}

func (s *service) serveNodeListeners(ctx context.Context, dir string, cfg Config) (func(), error) {
	closeRPC := func() {}
	if s.pool != nil {
		var err error
		closeRPC, err = s.serveRPC(ctx, dir, cfg.RPC)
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

func (s *service) openHost(cfg MemberConfig, dir string) error {
	var listen ma.Multiaddr
	var err error
	if cfg.Listen != "" {
		listen, err = ma.NewMultiaddr(cfg.Listen)
		if err != nil {
			return err
		}
	}
	s.gateways, err = peerAddresses(cfg.Gateways)
	if err != nil {
		return err
	}
	var tcpListen ma.Multiaddr
	if cfg.TCPListen != "" {
		tcpListen, err = ma.NewMultiaddr(cfg.TCPListen)
		if err != nil {
			return err
		}
	}
	var announced []ma.Multiaddr
	for _, raw := range []string{cfg.Announce, cfg.TCPAnnounce} {
		if raw == "" {
			continue
		}
		a, err := ma.NewMultiaddr(raw)
		if err != nil {
			return err
		}
		announced = append(announced, a)
	}
	key, err := networkKey(dir, false)
	if err != nil {
		return err
	}
	s.host, err = p2p.NewHost(key, s.node.RouteAuthority(), listen, tcpListen, s.gateways, cfg.Role == GatewayRole, announced...)
	if err == nil {
		s.host.SetTelemetry(s.metrics)
		if cfg.ReplayWitnessBytes == 0 && s.retention.Mode == HistoryArchive {
			cfg.ReplayWitnessBytes = p2p.ArchiveReplayWitnessBytes
		}
		s.host.ConfigureWitnessStore(filepath.Join(dir, "witness-transfer"), cfg.ReplayWitnessBytes)
	}
	return err
}

func (s *service) bootstrap(ctx context.Context, sourceDir string, count uint64) error {
	err := s.node.ReplayDirectory(ctx, sourceDir, count, s.signer)
	if err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
		s.host.Update(s.node.RouteAuthority())
	}
	return err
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
	var nextKeys time.Time
	var lastParent protocol.Head
	var production <-chan time.Time
	if s.role == ValidatorRole {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		production = tick.C
	}
	var keyRetry <-chan time.Time
	q := s.schedule()
	for ctx.Err() == nil {
		s.mu.Lock()
		if s.role == ValidatorRole {
			if err := s.restoreResult(ctx); err != nil && ctx.Err() == nil {
				telemetry.Log(ctx, slog.LevelWarn, "result recovery failed", "result", telemetry.Result(err))
			}
		}
		auth := s.node.RouteAuthority()
		s.mu.Unlock()
		var err error
		r, err = s.operatorRoute(ctx, auth, r, wallClock{}.Now())
		if err != nil {
			if errors.Is(err, consensus.ErrRouteSignerUnauthorized) {
				s.roleRoute.Store(nil)
				s.reportGateways(ctx, 0)
				s.reconcileRetired(ctx, q)
			} else if ctx.Err() == nil {
				telemetry.Log(ctx, slog.LevelWarn, "route signing failed", "result", telemetry.Result(err))
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		s.updateLinks(r)
		if auth.Head != lastParent || (!nextKeys.IsZero() && !time.Now().Before(nextKeys)) {
			lastParent = auth.Head
			s.recoverActivePublicKeys(ctx)
			nextKeys = time.Time{}
			keyRetry = nil
			if len(s.node.History().MissingActivePublicKeys()) > 0 {
				nextKeys = time.Now().Add(keyRevealInventoryInterval)
				keyRetry = time.After(time.Until(nextKeys))
			}
		}
		available := s.maintainGateways(ctx, q)
		if available && s.role == ValidatorRole {
			_ = s.produce(ctx, r, q)
		}
		select {
		case <-ctx.Done():
		case <-production:
		case <-keyRetry:
		case <-time.After(time.Until(time.Unix(int64(r.Record.Issued+protocol.RouteLifetimeSeconds/2), 0))): // #nosec G115 -- local route clock
		case <-s.links.changed:
		case <-s.host.Progress():
		case <-q.retry():
		}
	}
	return nil
}
func (s *service) reconcileRetired(ctx context.Context, q *syncSchedule) {
	for _, g := range s.gateways {
		attempt, stop := context.WithTimeout(ctx, 3*time.Second)
		if s.host.Connect(attempt, g) == nil {
			_ = s.scheduledSync(attempt, g, s.role == ValidatorRole, q)
		}
		stop()
	}
}

func (s *service) reportGateways(ctx context.Context, usable int) {
	if s.metrics != nil {
		if usable != s.usableGateways {
			telemetry.Log(ctx, slog.LevelInfo, "usable gateway count changed", "usable", usable)
			s.usableGateways = usable
		}
		s.metrics.Usable.WithLabelValues().Set(float64(usable))
	}
}
func (s *service) produce(ctx context.Context, r protocol.SignedRoute, q *syncSchedule) (retErr error) {
	ctx, end := telemetry.Start(ctx, "node", "produce")
	defer func() { end(telemetry.Result(retErr)) }()
	// Gateway synchronization can install a new parent and change the roster.
	s.mu.Lock()
	auth := s.node.RouteAuthority()
	s.mu.Unlock()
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
		prepare.Go(func() {
			start := time.Now()
			s.routes.Prepare(prepCtx, &circuit)
			elapsed := time.Since(start)
			timing.Lock()
			slowest = max(slowest, elapsed)
			timing.Unlock()
		})
		offers = append(offers, consensus.Offer{Index: idx, Direct: &circuit})
	}
	prepare.Wait()
	finish(telemetry.Result(ctx.Err()))
	telemetry.Log(ctx, slog.LevelInfo, "auction prepared", "targets", len(offers), "slowest_us", slowest.Microseconds(), "elapsed_us", time.Since(started).Microseconds())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node.Head() != auth.Head {
		return errors.New("auction parent changed during route discovery")
	}
	s.node.BeforeOpen = func() error {
		if err := s.checkOpenProgress(q); err != nil {
			return err
		}
		return s.checkGatewayLease(q)
	}
	defer func() { s.node.BeforeOpen = nil }()
	defer s.l1Offer.Store(nil)
	s.node.OnPublicAuction = func(a protocol.PublicAuction) { s.offerAuction(a, r) }
	height := s.node.Head().H + 1
	telemetry.Height(ctx, height)
	defer func() {
		if errors.Is(retErr, consensus.ErrSafetyHalt) {
			s.host.Update(s.node.RouteAuthority())
		}
		if retErr != nil && !errors.Is(retErr, errSyncing) && ctx.Err() == nil {
			result := telemetry.Result(retErr)
			if errors.Is(retErr, rolesigner.ErrAttemptClosed) {
				result = "closed_without_selection"
			}
			telemetry.Log(ctx, slog.LevelWarn, "auction failed", "height", height, "result", result)
		}
	}()
	raw, err := s.node.ProduceAuction(ctx, wallClock{}, s.signer, offers)
	if errors.Is(err, rolesigner.ErrAttemptClosed) && s.l1Archive != nil {
		return errors.Join(err, s.l1Archive.ReconcilePins(s.node.Head().H, s.l1SigningIntent))
	}
	if err != nil {
		return err
	}
	return s.installResult(ctx, raw)
}

// Called under the node coordinator before route discovery. Only a signed
// Result can be recovered locally. Other auction duties still need routes.
func (s *service) restoreResult(ctx context.Context) error {
	raw, err := s.node.ResumeSignedResult(ctx, s.signer)
	if err == nil && raw != nil {
		err = s.installResult(ctx, raw)
	}
	if errors.Is(err, consensus.ErrSafetyHalt) {
		s.host.Update(s.node.RouteAuthority())
	}
	return err
}

func (s *service) installResult(ctx context.Context, raw []byte) error {
	if err := s.node.Import(ctx, raw); err != nil {
		return err
	}
	s.signalHistory()
	s.active.Installed(s.node.Head().H)
	s.host.Update(s.node.RouteAuthority())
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

func (s *service) close() {
	if s.settlement != nil {
		_ = s.settlement.Close()
	}
	s.mu.Lock()
	s.stopping = true
	s.syncer.closed = true
	if step := s.syncer.active; step != nil {
		step.cancel()
		s.syncer.active = nil
	}
	s.mu.Unlock()
	s.syncer.workers.Wait()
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

func openNodeImage(ctx context.Context, dir string, img *genesis.Image) (*metisnode.Node, error) {
	if err := metisnode.ResumeSnapshot(dir, img); err != nil {
		return nil, err
	}
	if _, err := fs.Stat(os.DirFS(dir), "genesis"); errors.Is(err, os.ErrNotExist) {
		if img.Commitments.MigrationManifestHash != (common.Hash{}) {
			return nil, errors.New("install verified migration Genesis offline before startup")
		}
		if err := img.Install(dir); err != nil {
			return nil, err
		}
	}
	return metisnode.OpenNodeContext(ctx, dir, img)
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

func (s *service) openRole(ctx context.Context, cfg MemberConfig, dir string, img *genesis.Image) error {
	var err error
	if cfg.Role == ObserverRole || cfg.Role == GatewayRole {
		if cfg.Public {
			s.pool, err = txpool.NewConfigured(s.node.InstalledView, nil, cfg.TxPool)
		}
		return err
	}
	s.signer, err = s.openSigner(ctx, dir, cfg.Role, cfg.FinalizedHistory, img)
	if err != nil {
		return err
	}
	if cfg.Role == ValidatorRole {
		if cfg.Replay != nil {
			return s.bootstrap(ctx, cfg.Replay.Directory, cfg.Replay.Through)
		}
		return nil
	}
	s.index = *cfg.OperatorIndex
	s.prices = consensus.DefaultPoolBidPrices()
	if cfg.Sequencer.Bid != nil {
		s.prices = *cfg.Sequencer.Bid
	}
	s.updates = cfg.Sequencer.BidUpdatesGwei
	if uint64(len(s.updates)) >= rolesigner.MaxProposalChecksPerMember {
		return errors.New("too many bid updates")
	}
	var prior uint64
	for _, amount := range s.updates {
		if amount <= prior || s.prices.Mode != "fixed" || s.prices.MaxBidGwei != 0 && amount > s.prices.MaxBidGwei {
			return errors.New("bid updates require increasing fixed amounts within the local maximum")
		}
		prior = amount
	}
	s.pool, err = txpool.NewConfigured(s.node.InstalledView, cfg.OperatorIndex, cfg.TxPool)
	return err
}
