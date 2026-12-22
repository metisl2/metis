package noderun

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

// The two archives contain different signed results for H1 on the same Genesis.
func TestSyncForkEvidence(t *testing.T) {
	t.Chdir("../..")
	nodes := archivedServices(t, "consensus", "normal", "normal")
	remote := nodes[0]
	info := peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}
	for j, ahead := range []bool{false, true} {
		local := nodes[j+1]
		if err := local.host.Connect(t.Context(), info); err != nil {
			t.Fatal(err)
		}
		// A false status backed by the local original must not halt this node.
		remote.history.ServeSignedReplay(local.node.ExportSignedReplay)
		if err := local.synchronize(t.Context(), info, false); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
			t.Fatalf("unsigned head mismatch: %v", err)
		}
		remote.handlers(t.Context(), true)
		if ahead {
			dir := unpackHistory(t, "consensus")
			if err := remote.bootstrap(t.Context(), dir, 2); err != nil {
				t.Fatal(err)
			}
			// The advertised target must advance before injecting the wrong-height reply.
			awaitRemoteHead(t, local.host, info.ID, remote.commonHead())
			remote.history.ServeSignedReplay(func(uint64) (storage.SignedReplay, error) {
				return remote.node.ExportSignedReplay(1)
			})
			if err := local.synchronize(t.Context(), info, false); !errors.Is(err, p2p.ErrInvalidBundle) || local.node.Halted() || local.commonHead().H != 1 {
				t.Fatalf("wrong-height signed record entered conflict processing: %v", err)
			}
			remote.handlers(t.Context(), true)
		}
		if err := local.synchronize(t.Context(), info, false); !errors.Is(err, consensus.ErrSafetyHalt) {
			t.Fatalf("signed fork at overlap (peer ahead=%t): %v", ahead, err)
		}
		if len(local.node.RouteAuthority().Sequencers) != 0 {
			t.Fatal("halted node still authorizes core routes")
		}
	}
}

func unpackHistory(t *testing.T, archive string) string {
	t.Helper()
	dir := t.TempDir()
	testarchive.Extract(t, "spec/testvectors/"+archive+"-history.tar.gz", dir)
	return dir
}

// Open the independent PathDBs before replay so their history indexers initialize concurrently.
func archivedServices(t *testing.T, archives ...string) []*service {
	t.Helper()
	nodes := make([]*service, len(archives))
	for i := range nodes {
		nodes[i] = serviceAtGenesis(t, "spec/genesis", "")
	}
	for i, s := range nodes {
		if err := s.bootstrap(t.Context(), unpackHistory(t, archives[i]), 1); err != nil {
			t.Fatal(err)
		}
		s.handlers(t.Context(), true)
	}
	return nodes
}

func serviceAtGenesis(t *testing.T, sourceDir, mode string) *service {
	t.Helper()
	return serviceAtDataDir(t, t.TempDir(), sourceDir, mode)
}

func serviceAtDataDir(t *testing.T, dir, sourceDir, mode string) *service {
	t.Helper()
	nChain, img, err := openNodeWithMaterials(t.Context(), dir, sourceDir, developmentArtifacts)
	if err != nil {
		t.Fatal(err)
	}
	n := nChain.node
	t.Cleanup(func() { _ = n.Close() })
	key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	listen := ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1")
	var h *p2p.Host
	if mode == "" {
		h, err = p2p.New(key, n.RouteAuthority(), listen, nil)
	} else {
		h, err = p2p.NewPublic(key, n.RouteAuthority(), listen)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return &service{dataDir: dir, observer: mode != "", retention: historySettings{Mode: mode}, liveChain: nChain, stateGeneration: newStateGeneration(), host: h, image: img}
}

func TestOpenCatchesUpThroughSecondGateway(t *testing.T) {
	t.Chdir("../..")
	peersAtHeightOne := archivedServices(t, "consensus", "consensus", "consensus")
	local := peersAtHeightOne[0]
	first := peersAtHeightOne[1]
	second := peersAtHeightOne[2]
	if err := second.bootstrap(t.Context(), unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	if err := second.node.PruneWitnesses(2, 2); err != nil {
		t.Fatal(err)
	}
	for _, g := range []*service{first, second} {
		info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
		if err := local.host.Connect(t.Context(), info); err != nil {
			t.Fatal(err)
		}
		local.gateways = append(local.gateways, info)
	}
	awaitRemoteHead(t, local.host, second.host.ID(), second.commonHead())
	if sources := local.openSources(2); sources[0].ID != second.host.ID() || sources[1].ID != first.host.ID() {
		t.Fatal("did not prefer advertised parent")
	}
	open := protocol.SignedOpen{Open: protocol.Open{Parent: second.node.Head(), BidDeadline: (wallClock{}).Now() + consensus.BidWindowSeconds}}
	if _, err := local.receiveOpen(t.Context(), first.host.ID(), protocol.SignedRoute{}, &open); err == nil {
		t.Fatal("unsigned Open received a bid")
	}
	if local.node.Head() != second.node.Head() {
		t.Fatal("first gateway behind signed history prevented catch-up")
	}
}

func TestValidatorPublishesPrunedHistory(t *testing.T) {
	t.Chdir("../..")
	nodes := archivedServices(t, "consensus", "consensus", "consensus")
	validator, gateway := nodes[0], nodes[1]
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	validator.signer, err = testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = validator.signer.Close() }()
	addr := peer.AddrInfo{ID: gateway.host.ID(), Addrs: gateway.host.Addrs()}
	if err := validator.host.Connect(t.Context(), addr); err != nil {
		t.Fatal(err)
	}
	q := newSyncSchedule()
	if err := validator.scheduledSync(t.Context(), addr, true, q); err != nil {
		t.Fatal(err)
	}
	select {
	case <-validator.host.Progress():
	default:
	}
	if err := validator.bootstrap(t.Context(), unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	if err := validator.node.PruneWitnesses(1, 2); err != nil {
		t.Fatal(err)
	}
	select {
	case <-validator.host.Progress():
	default:
		t.Fatal("install did not wake publication")
	}
	replay, err := validator.node.ExportSignedReplay(2)
	if err != nil {
		t.Fatal(err)
	}
	unsignedRoute, err := protocol.MarshalSSZ(&p2p.ReplayPublication{Replay: replay})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := validator.host.Call(t.Context(), addr.ID, p2p.Publish, unsignedRoute); err == nil || gateway.commonHead().H != 1 {
		t.Fatalf("Gateway accepted publication without an authorized route: %v", err)
	}
	if err := validator.scheduledSync(t.Context(), addr, true, q); err != nil {
		t.Fatalf("publish H2 to Gateway at H%d: %v", gateway.commonHead().H, err)
	}
	if got, want := gateway.commonHead(), validator.commonHead(); got != want || got.H != 2 {
		t.Fatalf("Gateway head = %+v, want %+v", got, want)
	}
	other := nodes[2]
	backup := peer.AddrInfo{ID: other.host.ID(), Addrs: other.host.Addrs()}
	if err := validator.host.Connect(t.Context(), backup); err != nil {
		t.Fatal(err)
	}
	if err := validator.scheduledSync(t.Context(), backup, true, q); err != nil || other.commonHead() != validator.commonHead() {
		t.Fatal("A1 second Gateway publication", err)
	}
	if has, err := gateway.node.Records().HasWitness(2); err != nil || !has {
		t.Fatalf("locally generated Gateway witness at H2: %v", err)
	}
}

func TestCrossNetworkHistory(t *testing.T) {
	t.Chdir("../..")
	source := unpackHistory(t, "source")
	local := serviceAtGenesis(t, source, HistoryFull)
	remote := serviceAtGenesis(t, source, HistoryArchive)
	if err := remote.bootstrap(t.Context(), source, 1); err != nil {
		t.Fatal(err)
	}
	remote.handlers(t.Context(), false)
	addr := peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}
	if err := local.host.Connect(t.Context(), addr); err != nil {
		t.Fatal(err)
	}
	if err := local.synchronize(t.Context(), addr, false); err != nil || local.node.Head() != remote.node.Head() {
		t.Fatalf("same-network replay: %v", err)
	}
	network := t.TempDir()
	for _, name := range []string{"authority.json", "evidence.json"} {
		if err := os.Link(filepath.Join(source, name), filepath.Join(network, name)); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := genesis.ReadManifest(filepath.Join(source, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest.Instance[0] ^= 1
	networkID := protocol.NetworkInstanceID(manifest.Instance)
	validator := &manifest.Validator
	digest := protocol.ValidatorGenesisProofDigest(networkID, validator.Beneficiary, protocol.SigningKey{Algorithm: validator.Algorithm, PublicKey: validator.Key})
	validator.ProofOfPossession, err = testkeys.Sign(digest[:], auctionFixtureKey(t, 1).Private)
	if err != nil {
		t.Fatal(err)
	}
	for i := range manifest.Sequencers {
		member := &manifest.Sequencers[i]
		digest := protocol.SequencerGenesisProofDigest(networkID, uint64(i), member.Owner, member.Beneficiary, protocol.SigningKey{Algorithm: member.Algorithm, PublicKey: member.Key})
		member.ProofOfPossession, err = testkeys.Sign(digest[:], auctionFixtureKey(t, byte(i+2)).Private)
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(network, "manifest.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	img, err := genesis.Generate(network, developmentArtifacts)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(img.Commitments)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(network, "commitments.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	foreign := serviceAtGenesis(t, network, HistoryFull)
	if foreign.node.Config().ChainID.Cmp(local.node.Config().ChainID) != 0 ||
		foreign.node.RouteAuthority().Instance == local.node.RouteAuthority().Instance {
		t.Fatal("expected independent instances with the same EVM chain ID")
	}
	if err := foreign.host.Connect(t.Context(), addr); err != nil {
		t.Fatal(err)
	}
	if err := foreign.synchronize(t.Context(), addr, false); err == nil || foreign.node.Head().H != 0 {
		t.Fatalf("cross-network history: head %v, error %v", foreign.node.Head(), err)
	}
}

func TestOperatorRouteRenewal(t *testing.T) {
	t.Chdir("../..")
	s := serviceAtGenesis(t, "spec/genesis", "")
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s.signer, err = testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.signer.Close() })
	instance := s.image.NetworkInstanceID()
	auth := consensus.RouteAuthority{Instance: instance, SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Version),
		Validator: s.signer.Key().Record(protocol.NetworkInstanceID(instance))}
	s.role = ValidatorRole
	const issued = 100
	first, err := s.operatorRoute(t.Context(), auth, protocol.SignedRoute{}, issued)
	if err != nil {
		t.Fatal(err)
	}
	offline, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := s.operatorRoute(offline, auth, first, issued+1)
	if err != nil || !bytes.Equal(got.Signature, first.Signature) {
		t.Fatalf("cached route required backend: %v", err)
	}
	renewAt := issued + protocol.RouteLifetimeSeconds/2
	if _, err := s.operatorRoute(offline, auth, first, renewAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("renewal hid backend error: %v", err)
	}
	got, err = s.operatorRoute(t.Context(), auth, first, renewAt)
	if err != nil || got.Record.Issued != renewAt {
		t.Fatalf("route was not renewed: %v", err)
	}
	auth.Validator = protocol.KeyRecord{}
	if _, err := s.operatorRoute(t.Context(), auth, got, renewAt+1); !errors.Is(err, consensus.ErrRouteSignerUnauthorized) {
		t.Fatalf("cached route survived revocation: %v", err)
	}
}

func awaitRemoteHead(t *testing.T, h *p2p.Host, id peer.ID, want protocol.Head) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		got, _, err := h.RemoteProgress(ctx, id)
		if err == nil && got == want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("remote progress H=%d want %d: %v", got.H, want.H, err)
		case <-h.Progress():
		}
	}
}

func (s *service) synchronize(ctx context.Context, g peer.AddrInfo, validator bool) error {
	return s.scheduledSync(ctx, g, validator, newSyncSchedule())
}

func TestOpenSlowGatewayBudget(t *testing.T) { testSlowOpen(t, false, "") }
func TestDualRelayOpenCatchUp(t *testing.T)  { testSlowOpen(t, true, "") }

func TestBackgroundOpenBid(t *testing.T) {
	for _, mode := range []string{"reuse", "switch", "timeout"} {
		t.Run("A3_"+mode, func(t *testing.T) { testSlowOpen(t, false, mode) })
	}
}

func testSlowOpen(t *testing.T, relayed bool, mode string) {
	t.Chdir("../..")
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	first, second := nodes[0], nodes[1]
	local := serviceAtGenesis(t, "spec/genesis", "")
	local.role = SequencerRole
	waitForPathHistory(t, local)
	release, started := make(chan struct{}), make(chan struct{}, 1)
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var exports atomic.Int32
	first.history.ServeSignedReplay(func(h uint64) (storage.SignedReplay, error) {
		exports.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		if mode != "" {
			return first.node.ExportSignedReplay(h)
		}
		return storage.SignedReplay{}, errors.New("unavailable")
	})
	if mode == "timeout" {
		second.history.ServeSignedReplay(func(h uint64) (storage.SignedReplay, error) {
			<-release
			return second.node.ExportSignedReplay(h)
		})
	}
	for _, g := range nodes {
		info := peer.AddrInfo{ID: g.host.ID(), Addrs: g.host.Addrs()}
		local.gateways = append(local.gateways, info)
	}
	anchor, root := second.node.PublishedL1Anchor()
	facts := l1source.ArchivedFacts{anchor.Finality: anchor}
	v, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = v.Close() }()
	local.signer, err = testkeys.Open(t.TempDir(), auctionFixtureKey(t, 2).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = local.signer.Close() }()
	local.pool, err = txpool.New(local.node.InstalledView, &local.index)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = local.pool.Close() }()
	local.prices = consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 10, FundedGwei: 10}}
	auth := second.node.RouteAuthority()
	state, err := second.node.History().NativeAtHead(auth.Head)
	if err != nil {
		t.Fatal(err)
	}
	validator := second.host
	if relayed {
		core := func(authority consensus.RouteAuthority) *p2p.Host {
			key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			h, err := p2p.New(key, authority, nil, local.gateways)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close() })
			return h
		}
		validator = core(auth)
		local.host = core(local.node.RouteAuthority())
		local.host.ServeBids(ctx, local.receiveOpen, nil)
	}
	route, err := auth.Sign(ctx, v, protocol.ValidatorRoute(), []byte(validator.ID()), wallClock{}.Now())
	if err != nil {
		t.Fatal(err)
	}
	circuit := p2p.AuctionCircuit{Host: validator, Gateways: local.gateways, Route: route, Target: local.index}
	if relayed {
		seq, err := auth.Sign(ctx, local.signer, protocol.SequencerRoute(local.index), []byte(local.host.ID()), wallClock{}.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range local.gateways {
			if err := (p2p.Reservations{}).Ensure(ctx, validator, g, route); err != nil {
				t.Fatal(err)
			}
			if err := (p2p.Reservations{}).Ensure(ctx, local.host, g, seq); err != nil {
				t.Fatal(err)
			}
		}
		circuit.PrepareBids(ctx)
	}
	for _, g := range local.gateways {
		if err := local.host.Connect(ctx, g); err != nil {
			t.Fatal(err)
		}
		awaitRemoteHead(t, local.host, g.ID, auth.Head)
	}
	var background chan error
	if mode != "" {
		background = make(chan error, 1)
		go func() { background <- local.scheduledSync(ctx, local.gateways[0], false, newSyncSchedule()) }()
		select {
		case <-started:
			started <- struct{}{}
		case <-time.After(3 * time.Second):
			t.Fatal("no background request")
		}
		if mode == "reuse" {
			go func() {
				tick := time.NewTicker(time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-release:
						return
					case <-tick.C:
					}
					local.mu.Lock()
					joined := local.syncer.active != nil && local.syncer.active.waiters == 2
					local.mu.Unlock()
					if joined {
						unblock()
						return
					}
				}
			}()
		}
	}
	now := wallClock{}.Now()
	o, err := consensus.Open(auth.Head, auth.Validator, second.image, second.node.CurrentHeader(), root, now, protocol.FirstAttempt, state.Execution.MaxCandidateBytes)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := second.node.PublicPlan(root)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := v.SignOpen(ctx, &o, plan)
	if err != nil {
		t.Fatal(err)
	}
	var bid protocol.SignedBid
	if relayed {
		err = circuit.Bid(ctx, o, sig, func(provider string, read consensus.BidRead) error {
			if provider != string(local.host.ID()) {
				return errors.New("wrong Bid provider")
			}
			var readErr error
			bid, readErr = read(wallClock{}.Now)
			if readErr != nil {
				return readErr
			}
			return protocol.VerifySignature(auth.SignaturePolicy, protocol.BidSigning, &bid.Bid, bid.Signature, local.signer.Key())
		})
	} else {
		bid, err = local.receiveOpen(ctx, validator.ID(), route, &protocol.SignedOpen{Open: o, Signature: sig})
	}
	if mode != "" {
		before := local.commonHead()
		unblock()
		if e := <-background; e != nil || exports.Load() != 1 || local.commonHead() != auth.Head {
			t.Fatal("background", e, exports.Load())
		}
		if mode == "timeout" {
			if err == nil || bid.Bid.Amount != 0 || before.H != 0 {
				t.Fatal("unexpected Bid or install", err, before.H)
			}
			return
		}
		if err != nil || before != auth.Head {
			t.Fatal("parent or bid unavailable at bid time", err)
		}
		if e := protocol.VerifySignature(auth.SignaturePolicy, protocol.BidSigning, &bid.Bid, bid.Signature, local.signer.Key()); e != nil {
			t.Fatal(e)
		}
	}
	if err != nil || len(started) != 1 || local.commonHead() != auth.Head || bid.Bid.Amount != 10 || (wallClock{}).Now() > o.BidDeadline {
		t.Fatalf("first=%d head=%d bid=%d err=%v", len(started), local.commonHead().H, bid.Bid.Amount, err)
	}
	if p := readLocalStatus(t, local).Production; p.Duty != "bid" || p.Stage != "bid_pending" || p.ParentBlockID != auth.Head.BlockID || p.FreshOpen != nil {
		t.Fatalf("missing live Sequencer bid: %+v", p)
	}
}
