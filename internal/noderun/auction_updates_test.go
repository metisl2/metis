package noderun

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

// Record arrival and journal completion on the Validator side of the actual
// circuit. The last bidder waits for every other durable receipt.
type measuredOffer struct {
	*p2p.AuctionCircuit
	arrival, durable time.Time
	notify           chan struct{}
	err              error
}

func (d *measuredOffer) Bid(ctx context.Context, o protocol.Open, sig protocol.NativeSignature, receive consensus.BidReceiver) error {
	d.err = d.AuctionCircuit.Bid(ctx, o, sig, func(peer string, read consensus.BidRead) error {
		if err := receive(peer, func(complete func() uint64) (protocol.SignedBid, error) {
			return read(func() uint64 { at := complete(); d.arrival = time.Now(); return at })
		}); err != nil {
			return err
		}
		d.durable = time.Now()
		if d.notify != nil {
			d.notify <- struct{}{}
		}
		return nil
	})
	return d.err
}

func auctionFixtureKey(t *testing.T, seed byte) testkeys.Key {
	t.Helper()
	k, err := crypto.ToECDSA(common.LeftPadBytes([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return testkeys.Key{Private: k}
}

func auctionImage(t *testing.T, count int, saturate bool) *genesis.Image {
	t.Helper()
	m, err := genesis.ReadManifest(testGenesis + "/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if saturate {
		m.MaxBidGwei = rolesigner.MaxProposalChecksPerMember + 1
	}
	for len(m.Sequencers) < count {
		i := len(m.Sequencers)
		k := auctionFixtureKey(t, byte(i+2))
		pub := k.PublicKey()
		member := genesis.Member{Algorithm: pub.Algorithm, Key: pub.PublicKey, Beneficiary: k.Address(), Owner: k.Address(), BondGwei: m.Sequencers[0].BondGwei, BidBalanceGwei: m.Sequencers[0].BidBalanceGwei}
		digest := protocol.SequencerGenesisProofDigest(protocol.NetworkInstanceID(m.Instance), uint64(i), member.Owner, member.Beneficiary, pub)
		member.ProofOfPossession, err = testkeys.Sign(digest[:], k.Private)
		if err != nil {
			t.Fatal(err)
		}
		m.LiquidGwei -= member.BondGwei + member.BidBalanceGwei
		m.Sequencers = append(m.Sequencers, member)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return testgenesis.FreshPackageFrom(t, path, testGenesis, developmentArtifacts)
}

// Replace member 63 with 64 by ordinary signed transactions and a key
// reveal. Both nodes replay the full history before opening live circuits.
func sparseAuctionParent(t *testing.T, n *node.Node, replicas []*liveChain, v, seq *rolesigner.Signer) {
	t.Helper()
	m, err := genesis.ReadManifest(testGenesis + "/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(developmentArtifacts + "/L2RequestHub.sol/L2RequestHub.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct{ ABI json.RawMessage }
	if err = json.Unmarshal(data, &contract); err != nil {
		t.Fatal(err)
	}
	hub, err := abi.JSON(bytes.NewReader(contract.ABI))
	if err != nil {
		t.Fatal(err)
	}
	nonces := map[byte]uint64{}
	address := protocol.RequestHubAddress()
	tx := func(seed byte, to common.Address, gwei uint64, method string, args ...any) []byte {
		t.Helper()
		var data []byte
		if method != "" {
			data, err = hub.Pack(method, args...)
			if err != nil {
				t.Fatal(err)
			}
		}
		value := new(big.Int).Mul(new(big.Int).SetUint64(gwei), big.NewInt(params.GWei))
		if method == "createSequencer" {
			value.Add(value, m.KeyRevealDAFeeWei.ToInt())
		}
		key := auctionFixtureKey(t, seed)
		signed, err := types.SignNewTx(key.Private, types.LatestSigner(n.Config()), &types.DynamicFeeTx{ChainID: n.Config().ChainID, Nonce: nonces[seed], GasFeeCap: big.NewInt(2 * params.GWei), GasTipCap: big.NewInt(1), Gas: 8000000, To: &to, Value: value, Data: data})
		if err != nil {
			t.Fatal(err)
		}
		nonces[seed]++
		raw, err := signed.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	clock := nativeSigningClock(n.Head().Time)
	block := func(input protocol.Quote, reveals ...protocol.KeyRevealSidecar) {
		t.Helper()
		raw, err := n.Produce(t.Context(), &clock, v, seq, input, reveals...)
		if err != nil {
			t.Fatal(err)
		}
		if err = n.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		for _, chain := range replicas {
			replica := chain.node
			if err = replica.Import(t.Context(), raw); err != nil {
				t.Fatal(err)
			}
		}
	}
	block(protocol.Quote{Transactions: [][]byte{
		tx(3, auctionFixtureKey(t, 65).Address(), 35000000, ""),
		tx(3, m.HubOwner, 35000000, ""),
		tx(65, address, 0, "exitSequencer", uint64(63)),
		tx(4, address, 0, "authorizeSequencerCreation", m.LiquidRecipient),
	}})
	if len(n.RouteAuthority().Sequencers) != 63 {
		t.Fatal("exit did not free a slot")
	}
	newKey := auctionFixtureKey(t, 66)
	pub := newKey.PublicKey()
	network := protocol.NetworkInstanceID(m.Instance)
	bond := m.Sequencers[0].BondGwei
	reveal := struct {
		KeyID  [32]byte
		Refund common.Address
		TipWei *big.Int
	}{pub.ID(network), m.LiquidRecipient, new(big.Int)}
	block(protocol.Quote{Transactions: [][]byte{
		tx(3, address, bond, "createSequencer", newKey.Address(), bond, reveal),
	}})
	_, before, err := n.InstalledView().NativeStateAt(n.Head().H)
	if err != nil {
		t.Fatal(err)
	}
	request, err := before.PendingKeyRequest(2)
	if err != nil {
		t.Fatal(err)
	}
	digest := request.ProofDigest(address)
	proof, err := testkeys.Sign(digest[:], newKey.Private)
	if err != nil {
		t.Fatal(err)
	}
	sidecar, err := protocol.NewKeyRevealSidecar(network, 2, pub.Algorithm, pub.PublicKey, proof)
	if err != nil {
		t.Fatal(err)
	}
	block(protocol.Quote{KeyReveals: []protocol.KeyRevealCommitment{sidecar.Reveal}}, sidecar)
	block(protocol.Quote{Transactions: [][]byte{
		tx(4, address, 0, "authorizeSequencer", uint64(64), true),
		tx(3, address, 300, "topUpBid", uint64(64)),
	}})
	if a := n.RouteAuthority(); len(a.Sequencers) != 64 || a.Sequencers[64] != pub.Record(network) {
		t.Fatal("sparse registration missing")
	}
}

type auctionCase struct {
	name               string
	count              int
	deadline, saturate bool
}

func TestWarmAuctionRoutes(t *testing.T) {
	t.Run("D1_ten_sequencers", func(t *testing.T) { runRelayAuction(t, auctionCase{count: 10}) })
}
func TestRelayAuction(t *testing.T) {
	for _, tc := range []auctionCase{
		{name: "raise", count: 1},
		{name: "concurrent", count: 64},
		{name: "deadline", count: 64, deadline: true},
		{name: "saturate", count: 64, saturate: true},
	} {
		t.Run(tc.name, func(t *testing.T) { runRelayAuction(t, tc) })
	}
}
func runRelayAuction(t *testing.T, tc auctionCase) {
	var warm p2p.AuctionRoutes
	defer warm.Close()
	if tc.count == 64 && os.Getenv("METIS_BID_PRESSURE") != "1" {
		t.Skip("set METIS_BID_PRESSURE=1 for 64 live circuits")
	}
	var img *genesis.Image
	if tc.count == 1 {
		var err error
		img, err = genesis.BuildApproved(cmp.Or(os.Getenv("METIS_GENESIS_SOURCE_DIR"), testGenesis), developmentArtifacts)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		img = auctionImage(t, tc.count, tc.saturate)
	}
	nChain, err := openNodeImage(t.Context(), t.TempDir(), img)
	if err != nil {
		t.Fatal(err)
	}
	n := nChain.node
	t.Cleanup(func() { _ = n.Close() })
	// Keep distinct signers, journals and circuits. Split every full
	// roster across four replicas so a single test coordinator does not
	// serialize all 64 clients' first bids within the signed window.
	replicaCount := 1
	if tc.count == 64 {
		replicaCount = 4
	}
	replicas := make([]*liveChain, replicaCount)
	for i := range replicas {
		replicaChain, err := openNodeImage(t.Context(), t.TempDir(), img)
		if err != nil {
			t.Fatal(err)
		}
		replica := replicaChain.node
		t.Cleanup(func() { _ = replica.Close() })
		replicas[i] = replicaChain
	}
	anchor := img.Anchor()
	key := func(seed byte, dir string) *rolesigner.Signer {
		s, err := testkeys.Open(dir, auctionFixtureKey(t, seed).Private, l1source.ArchivedFacts{anchor.Finality: anchor})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	dir := t.TempDir()
	v := key(1, dir)
	if tc.count == 64 {
		sparseAuctionParent(t, n, replicas, v, key(2, t.TempDir()))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	a := n.RouteAuthority()
	newHost := func(listen ma.Multiaddr, gateways []peer.AddrInfo) *p2p.Host {
		priv, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h, err := p2p.New(priv, a, listen, gateways)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return h
	}
	var gateways []peer.AddrInfo
	var relays []*p2p.Host
	for range 2 {
		g := newHost(ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"), nil)
		relays = append(relays, g)
		gateways = append(gateways, peer.AddrInfo{ID: g.ID(), Addrs: g.Addrs()})
	}
	core := func(s *rolesigner.Signer, role protocol.RouteIdentity) (*p2p.Host, protocol.SignedRoute) {
		h := newHost(nil, gateways)
		route, err := a.Sign(ctx, s, role, []byte(h.ID()), wallClock{}.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err = (p2p.Reservations{}).Ensure(ctx, h, gateways[0], route); err != nil {
			t.Fatal(role, err)
		}
		if tc.count == 10 {
			if err = (p2p.Reservations{}).Ensure(ctx, h, gateways[1], route); err != nil {
				t.Fatal(err)
			}
		}
		return h, route
	}
	vh, route := core(v, protocol.ValidatorRoute())
	warm.Roster(a.Sequencers)
	var invited sync.Map
	offers := make([]consensus.Offer, tc.count)
	received := make(chan struct{}, tc.count)
	var wg sync.WaitGroup
	var winner *service
	retransmits := make(map[uint64]chan error)
	for i := range tc.count {
		index := uint64(i)
		if i == 63 {
			index = 64
		}
		replicaChain := replicas[i%len(replicas)]
		replica := replicaChain.node
		signer := key(byte(index+2), t.TempDir())
		pool, err := txpool.New(replica.InstalledView, &index)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		h, r := core(signer, protocol.SequencerRoute(index))
		s := &service{liveChain: replicaChain, signer: signer, host: h, gateways: gateways, index: index, role: SequencerRole, pool: pool,
			prices: consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 10, FundedGwei: 10}}}
		s.roleRoute.Store(&r)
		d := &measuredOffer{AuctionCircuit: &p2p.AuctionCircuit{Host: vh, Gateways: gateways, Route: route, Target: index}, notify: received}
		if i == tc.count-1 {
			winner = s
			d.notify = nil
			if tc.count == 1 {
				s.updates = []uint64{12}
			} else {
				s.prices.Fixed.EmptyGwei = 12
			}
		}
		if tc.saturate {
			s.prices.Fixed.EmptyGwei = 1
			for amount := uint64(2); amount <= rolesigner.MaxProposalChecksPerMember; amount++ {
				s.updates = append(s.updates, amount)
			}
		}
		s.handlers(ctx, false)
		if tc.count > 1 && !tc.saturate {
			var ack chan error
			if tc.deadline && i%2 == 0 {
				ack = make(chan error, 1)
				retransmits[index] = ack
			}
			h.ServeBids(ctx, func(ctx context.Context, id peer.ID, route protocol.SignedRoute, o *protocol.SignedOpen) (protocol.SignedBid, error) {
				if tc.count == 10 {
					invited.Store(index, o.Open)
				}
				bid, err := s.receiveOpen(ctx, id, route, o)
				if err != nil {
					return bid, err
				}
				if tc.deadline {
					if err = (wallClock{}).WaitUntil(ctx, o.Open.BidDeadline); err != nil {
						return bid, err
					}
				}
				if i == tc.count-1 {
					for range tc.count - 1 {
						select {
						case <-received:
						case <-ctx.Done():
							return bid, ctx.Err()
						}
					}
				}
				return bid, nil
			}, func(ctx context.Context, id peer.ID, o protocol.SignedOpen, bid protocol.SignedBid) {
				if ack != nil {
					ack <- h.SendBidUpdate(ctx, gateways, id, r, bid)
				}
			})
		}
		offers[i] = consensus.Offer{Index: index, Direct: d}
		wg.Go(func() {
			if tc.count == 10 {
				warm.Prepare(ctx, d.AuctionCircuit)
				d.AuctionCircuit = &p2p.AuctionCircuit{Host: vh, Gateways: gateways, Route: route, Target: index}
				warm.Prepare(ctx, d.AuctionCircuit)
			} else {
				d.PrepareBids(ctx)
			}
		})
	}
	wg.Wait()
	if tc.count == 10 {
		local := &service{host: vh, liveChain: nChain, gateways: gateways}
		q := newSyncSchedule()
		for _, g := range gateways {
			if err := local.scheduledSync(ctx, g, true, q); err != nil {
				t.Fatal(err)
			}
		}
		changed := a
		changed.Head.H++
		relays[1].Update(changed)
		awaitRemoteHead(t, vh, gateways[1].ID, changed.Head)
		_, blocked := n.ProduceBlock(ctx, wallClock{}, v, node.Production{Offers: offers, BeforeOpen: func() error { return local.checkOpenProgress(q) }})
		duty, err := v.AuctionDuty(a.Head.H+1, protocol.FirstAttempt)
		if !errors.Is(blocked, errSyncing) || err != nil || duty.Open != nil {
			t.Fatal("warm preparation signed a stale Open", blocked, err)
		}
		relays[1].Update(a)
		vh.RequestRefresh(gateways[1].ID, vh.ProgressPaths(gateways[1].ID)[0])
		awaitRemoteHead(t, vh, gateways[1].ID, a.Head)
		if err = local.scheduledSync(ctx, gateways[1], true, q); err != nil {
			t.Fatal(err)
		}
		if err = local.checkOpenProgress(q); err != nil {
			t.Fatal(err)
		}
	}
	var signed time.Time
	v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.SelectionSigning && stage == "signature" {
			signed = time.Now()
		}
	}
	metrics, err := telemetry.New(ctx, telemetry.Config{}, "validator", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	ctx = metrics.Context(ctx)
	var observed protocol.Open
	p := node.Production{Offers: offers}
	if tc.saturate {
		p.OnPublicAuction = func(a protocol.PublicAuction) { observed = a.Open }
	}
	started := time.Now()
	raw, err := n.ProduceBlock(ctx, wallClock{}, v, p)
	var arrival, durable time.Time
	for i, offer := range offers {
		d := offer.Direct.(*measuredOffer)
		if d.err != nil || d.durable.IsZero() {
			t.Errorf("member %d missing first bid: %v", i, d.err)
		}
		if d.arrival.After(arrival) {
			arrival = d.arrival
		}
		if d.durable.After(durable) {
			durable = d.durable
		}
	}
	if tc.saturate {
		checkSaturatedAuction(t, metrics, v, observed, raw, err, dir, started, signed)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tc.count == 10 {
		for idx := range a.Sequencers {
			got, ok := invited.Load(idx)
			if !ok || got != r.Open {
				t.Fatalf("missing or mismatched Open for %d", idx)
			}
		}
		t.Log("all ten permanent indices received the same Open")
	}
	if r.Header.Kind != uint8(protocol.Normal) || r.Winner.Bid.SequencerIndex != winner.index || r.Winner.Bid.Amount != 12 || r.Selection.SignedTime != r.Open.SelectionDeadline {
		t.Fatalf("kind %d winner %d amount %d selection %d deadline %d", r.Header.Kind, r.Winner.Bid.SequencerIndex, r.Winner.Bid.Amount, r.Selection.SignedTime, r.Open.SelectionDeadline)
	}
	if tc.deadline {
		if len(retransmits) != 32 {
			t.Fatalf("expected 32 retransmissions, got %d", len(retransmits))
		}
		for index, ack := range retransmits {
			select {
			case err := <-ack:
				if err != nil {
					t.Fatalf("duplicate %d: %v", index, err)
				}
			case <-ctx.Done():
				t.Fatalf("missing duplicate ACK for %d: %v", index, ctx.Err())
			}
		}
	}
	bids, err := v.BidReceipts(r.Open)
	if err != nil || len(bids) != max(2, tc.count) || bids[len(bids)-1].Bid != r.Winner.Bid {
		t.Fatalf("receipts %d: %v", len(bids), err)
	}
	for _, b := range bids[:len(bids)-1] {
		if b.Bid.Amount != 10 {
			t.Fatal("changed initial price")
		}
	}
	if tc.deadline {
		for _, o := range offers {
			if o.Direct.(*measuredOffer).arrival.Unix() != int64(r.Open.BidDeadline) {
				t.Fatal("bid outside final second")
			}
		}
	}
	provider, err := v.BidProvider(r.Open, r.Winner)
	if err != nil || provider != string(winner.host.ID()) {
		t.Fatal("wrong reveal source", err)
	}
	if p := readLocalStatus(t, winner).Production; p.Duty != "bid" || p.Stage != "delivering" || p.ParentBlockID != r.Open.Parent.BlockID || p.FreshOpen != nil {
		t.Fatalf("winning Sequencer did not report delivery: %+v", p)
	}
	_, input, err := winner.signer.Intent(r.Open.Height, protocol.BidSigning, r.Open.Attempt, uint64(12))
	if err != nil {
		t.Fatal(err)
	}
	delivery, err := protocol.DecodeCandidateDelivery(input, r.Winner.Descriptor)
	if err != nil || !bytes.Equal(r.OriginalInput, delivery.OriginalInput) {
		t.Fatal("wrong reveal", err)
	}
	_, before, err := n.InstalledView().NativeStateAt(r.Open.Parent.H)
	if err != nil {
		t.Fatal(err)
	}
	replica := replicas[0].node
	if err = errors.Join(n.Import(ctx, raw), replica.Import(ctx, raw)); err != nil {
		t.Fatal(err)
	}
	_, after, err := n.InstalledView().NativeStateAt(r.Open.Height)
	if err != nil || n.Head() != replica.Head() || before.Members[winner.index].BidBalanceGwei-after.Members[winner.index].BidBalanceGwei != 12 || before.Custody.BidBalanceGwei-after.Custody.BidBalanceGwei != 12 {
		t.Fatal("unexpected settlement", err)
	}
	checkAuctionWork(t, metrics, tc.count, len(bids))
	size, err := storage.DatabaseFileBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first responses %d final arrival %s durable %s selection signed %s journal %d bytes", tc.count, arrival.Sub(started), durable.Sub(started), signed.Sub(started), size)
}

// Offer every member the full sequence of amounts under real time. Only
// completed raises enter the journal. Record actual throughput separately from
// the all-slots test, which uses a controlled clock.
func checkSaturatedAuction(t *testing.T, metrics *telemetry.Node, v *rolesigner.Signer, o protocol.Open, raw []byte, result error, dir string, started, signed time.Time) {
	t.Helper()
	bids, err := v.BidReceipts(o)
	if err != nil {
		t.Fatal(err)
	}
	checkAuctionWork(t, metrics, protocol.MaxSequencers, len(bids))
	highest := make(map[uint64]uint64)
	var best uint64
	for _, entry := range bids {
		b := entry.Bid
		if b.Amount != highest[b.SequencerIndex]+1 || b.Amount > rolesigner.MaxProposalChecksPerMember {
			t.Fatal("missing or duplicate raise", b.SequencerIndex, b.Amount)
		}
		highest[b.SequencerIndex] = b.Amount
		best = max(best, b.Amount)
	}
	if len(highest) != protocol.MaxSequencers || best < 2 {
		t.Fatalf("members %d highest amount %d", len(highest), best)
	}
	size, err := storage.DatabaseFileBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("live saturation: %d durable originals of %d configured, highest %d Gwei, journal %d bytes", len(bids), protocol.MaxSequencers*rolesigner.MaxProposalChecksPerMember, best, size)
	if errors.Is(result, rolesigner.ErrAttemptClosed) {
		attempt, err := v.ActiveAttempt(o.Height, protocol.FirstAttempt)
		if err != nil || attempt != o.Attempt+1 || !signed.IsZero() || len(raw) != 0 {
			t.Fatal("unsafe timeout", attempt, err)
		}
		t.Logf("selection timed out and attempt closed in %s", time.Since(started))
		return
	}
	if result != nil {
		t.Fatal(result)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	if record.Open != o || record.Header.Kind != uint8(protocol.Normal) || record.Winner.Bid.Amount != best || highest[record.Winner.Bid.SequencerIndex] != best || record.Selection.SignedTime > o.SelectionDeadline || signed.IsZero() {
		t.Fatal("wrong live saturation outcome")
	}
	t.Logf("selection signed %s, winner %d", signed.Sub(started), record.Winner.Bid.SequencerIndex)
}

func checkAuctionWork(t *testing.T, metrics *telemetry.Node, count, admitted int) {
	t.Helper()
	work := func(stage string) int { return int(testutil.ToFloat64(metrics.BidWork.WithLabelValues(stage))) }
	if work("frozen") != count || work("comparisons") != count-1 || work("admitted") != admitted {
		t.Fatal("wrong freeze counts", work("frozen"), work("comparisons"), work("admitted"))
	}
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "metis_auction_stage_duration_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "stage" && (label.GetValue() == "bid_verify" || label.GetValue() == "freeze") {
					t.Logf("%s %s", label.GetValue(), time.Duration(metric.GetHistogram().GetSampleSum()*float64(time.Second)))
				}
			}
		}
	}
	t.Logf("peak handoffs %d workers %d comparisons %d", work("handoffs_peak"), work("workers"), work("comparisons"))
}
