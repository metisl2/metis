package p2p

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

func TestDedicatedRelays(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	auth := consensus.RouteAuthority{SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Profile), Operators: make(map[uint64]protocol.KeyRecord)}
	keys := make(map[protocol.KeyRecord][]byte)
	auth.PublicKey = func(ref protocol.KeyRecord) ([]byte, error) { return keys[ref], nil }
	var signers []*rolesigner.Signer
	for i := range 2 {
		k, err := ethcrypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		key := (testkeys.Key{Private: k}).PublicKey()
		ref := key.Record(protocol.NetworkInstanceID(auth.Instance))
		auth.Operators[uint64(i)], keys[ref] = ref, key.PublicKey
		s, err := testkeys.Open(t.TempDir(), k, l1source.Reference{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		signers = append(signers, s)
	}
	create := func(addr ma.Multiaddr, gs []peer.AddrInfo) *Host {
		k, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h, err := New(k, auth, addr, gs)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	var gs []peer.AddrInfo
	var gateways []*Host
	for range 2 {
		h := create(ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"), nil)
		gateways = append(gateways, h)
		gs = append(gs, peer.AddrInfo{ID: h.ID(), Addrs: h.Addrs()})
	}
	t.Cleanup(func() {
		if gateways[1] != nil {
			_ = gateways[1].Close()
		}
	})
	var cores []*Host
	var routes []protocol.SignedRoute
	for i := range 2 {
		h := create(nil, gs)
		cores = append(cores, h)
		defer func() { _ = h.Close() }()
		r, err := auth.Sign(t.Context(), signers[i], uint64(i), []byte(h.ID()), uint64(time.Now().Unix()))
		if err != nil {
			t.Fatal(err)
		}
		metrics, err := telemetry.New(ctx, telemetry.Config{}, "sequencer", io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		h.SetTelemetry(metrics)
		routes = append(routes, r)
		held := make(Reservations)
		invalid := r
		invalid.Record.Peer = nil
		if err := held.Ensure(ctx, h, gs[0], invalid); err == nil || testutil.CollectAndCount(metrics.Reservations) != 0 {
			t.Fatal("failed route registration counted as a reservation")
		}
		for _, g := range gs {
			if err = held.Ensure(ctx, h, g, r); err != nil {
				t.Fatal(err)
			}
		}
		if testutil.ToFloat64(metrics.Reservations.WithLabelValues("create", "ok")) != 2 {
			t.Fatal("missing relay reservations")
		}
	}
	payload := bytes.Repeat([]byte{23}, 4096)
	packet := maximumSelectionPacket()
	cores[1].ServeSelections(ctx, func(_ context.Context, _ peer.ID, _ protocol.SignedRoute, got *SelectionPacket) (<-chan []byte, error) {
		if !bytes.Equal(got.Record.Winner.Signature, packet.Record.Winner.Signature) || got.Record.Body.Recovery.DecisionRecoveryRound != 1 || !bytes.Equal(got.Plan, packet.Plan) {
			return nil, errors.New("incomplete selection packet")
		}
		ready := make(chan []byte, 1)
		ready <- payload
		return ready, nil
	})
	dial := func(g peer.AddrInfo) {
		p, err := cores[0].Resolve(ctx, g, 1)
		if err != nil {
			t.Fatal(err)
		}
		var raw []byte
		circuit := AuctionCircuit{Host: cores[0], Gateways: []peer.AddrInfo{g}, Target: 1, Route: routes[0]}
		_, err = circuit.Reveal(ctx, consensus.DirectDelivery{
			Record: &packet.Record, Plan: packet.Plan, Deadline: routeTime() + 2,
			Receive: func(read func() ([]byte, error)) error {
				var err error
				raw, err = read()
				return err
			},
			RecordExchange: func(*protocol.CircuitWindow, bool) error { return nil },
		})
		if err != nil || !bytes.Equal(raw, payload) {
			t.Fatalf("delivery: %v", err)
		}
		for _, c := range cores[0].Network().ConnsToPeer(p) {
			if !cores[0].gate.circuit(c.RemoteMultiaddr()) {
				t.Fatal("direct core connection")
			}
		}
	}
	dial(gs[0])
	if err := gateways[0].Close(); err != nil {
		t.Fatal(err)
	}
	dial(gs[1])
	auction := common.Hash{3}
	cores[0].ServeL1Witness(ctx, func(id common.Hash) ([]byte, error) {
		if id != auction {
			return nil, errors.New("auction witness unavailable")
		}
		return payload, nil
	})
	if witness, err := cores[1].FetchL1Witness(ctx, gs, cores[0].ID(), routes[1], auction); err != nil || !bytes.Equal(witness, payload) {
		t.Fatalf("sequencer did not retrieve its exact witness through the surviving relay: %v", err)
	}
	circuit := cores[1].Network().ConnsToPeer(cores[0].ID())[0]
	if _, err := cores[1].FetchL1Witness(ctx, gs, cores[0].ID(), routes[1], common.Hash{4}); err == nil {
		t.Fatal("validator served evidence for an unknown auction")
	}
	if _, err := cores[1].FetchL1Witness(ctx, gs, cores[0].ID(), routes[0], auction); err == nil {
		t.Fatal("validator route authorized a sequencer witness request")
	}
	if circuit.IsClosed() {
		t.Fatal("failed witness request closed the active auction circuit")
	}
	reduced := auth
	reduced.Operators = map[uint64]protocol.KeyRecord{0: auth.Operators[0]}
	gateways[1].Update(reduced)
	if !gateways[1].AllowReserve(cores[0].ID(), nil) {
		t.Fatal("validator lost access after sequencer revocation")
	}
	if gateways[1].AllowReserve(cores[1].ID(), nil) || gateways[1].AllowConnect(cores[0].ID(), nil, cores[1].ID()) {
		t.Fatal("revoked peer retains access")
	}
	if _, err := cores[0].Resolve(ctx, gs[1], 1); err == nil {
		t.Fatal("revoked route available")
	}
	if err := gateways[1].Close(); err != nil {
		t.Fatal(err)
	}
	gateways[1] = nil
	for _, c := range cores[0].Network().ConnsToPeer(cores[1].ID()) {
		_ = c.Close()
	}
	directAddr := gs[1].Addrs[0]
	if cores[0].gate.InterceptAddrDial(cores[1].ID(), directAddr) {
		t.Fatal("core permits direct dial")
	}
	closed, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := cores[0].Call(closed, cores[1].ID(), Status, nil); err == nil {
		t.Fatal("core reachable with both relays down")
	}
}
