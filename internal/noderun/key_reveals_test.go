package noderun

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/internal/testsigner"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

func TestKeyRevealPropagation(t *testing.T) {
	t.Chdir("../..")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	const genesisDir = "spec/genesis"
	f, err := os.Open("spec/testvectors/requests/TestOperatorRotation.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = z.Close() }()
	var history struct {
		Steps []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(z).Decode(&history); err != nil {
		t.Fatal(err)
	}
	rotated, err := protocol.DecodeRecord(history.Steps[1].Record)
	if err != nil {
		t.Fatal(err)
	}
	var input protocol.Input
	if err := p2p.Decode(rotated.OriginalInput, &input); err != nil || len(input.KeyReveals) == 0 {
		t.Fatalf("rotation fixture lacks the reveal: %v", err)
	}
	reveal := input.KeyReveals[0]
	revealRaw, err := protocol.MarshalSSZ(&reveal)
	if err != nil {
		t.Fatal(err)
	}
	bad := serviceAtGenesis(t, genesisDir, "")
	good := serviceAtGenesis(t, genesisDir, "")
	gateways := []peer.AddrInfo{{ID: bad.host.ID(), Addrs: bad.host.Addrs()}, {ID: good.host.ID(), Addrs: good.host.Addrs()}}
	core := func() *service {
		n, _, err := openNodeWithMaterials(ctx, t.TempDir(), genesisDir, developmentArtifacts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h, err := p2p.New(key, n.RouteAuthority(), nil, gateways)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		return &service{node: n, mu: n.Coordinator(), host: h}
	}
	a, b := core(), core()
	install := func(s *service, step int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.node.Import(ctx, history.Steps[step].Record); err != nil {
			t.Fatal(err)
		}
		s.host.Update(s.node.RouteAuthority())
	}
	register := func(s *service, index uint64, gateway peer.AddrInfo) {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{byte(index + 1)}, 32))
		if err != nil {
			t.Fatal(err)
		}
		signer, err := testsigner.Open(t.TempDir(), key, l1source.Reference{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = signer.Close() }()
		s.mu.Lock()
		auth := s.node.RouteAuthority()
		s.mu.Unlock()
		route, err := auth.Sign(ctx, signer, index, []byte(s.host.ID()), wallClock{}.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := (p2p.Reservations{}).Ensure(ctx, s.host, gateway, route); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(s *service) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, ok := s.node.KeyReveal(reveal.Sequence)
		return ok
	}
	install(a, 0)
	install(good, 0)
	keyID := protocol.ConsensusKeyID(protocol.NetworkInstanceID(a.node.RouteAuthority().Instance), reveal.Algorithm, reveal.PublicKey)
	items := []p2p.KeyRevealAnnouncement{{Sequence: reveal.Sequence, KeyID: keyID, Size: uint32(len(revealRaw))}}
	badProof := reveal
	badProof.Proof = bytes.Clone(reveal.Proof)
	badProof.Proof[0] ^= 1
	var served, badEmpty atomic.Uint64
	var laggedScan atomic.Bool
	// The gateway serves various replies under the same valid metadata.
	badReplies := make(chan protocol.KeyReveal, 2)
	badReplies <- badProof
	short := reveal
	short.Proof = short.Proof[:len(short.Proof)-1]
	badReplies <- short
	bad.host.ServeKeyReveals(ctx, false, func(after uint64) []p2p.KeyRevealAnnouncement {
		if after >= reveal.Sequence {
			laggedScan.Store(true)
			return nil
		}
		return items
	}, func([]p2p.KeyRevealAnnouncement) []protocol.KeyReveal {
		select {
		case v := <-badReplies:
			return []protocol.KeyReveal{v}
		default:
			badEmpty.Add(1)
			return nil
		}
	}, func(peer.ID, []p2p.KeyRevealAnnouncement) {})
	if err := b.host.Connect(ctx, gateways[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := b.host.FetchKeyRevealInventory(ctx, gateways[0].ID, 0); err == nil {
		t.Fatal("unregistered hidden peer received inventory")
	}
	if usage := bad.host.BackgroundUsage(); usage.PeakStreams != 0 {
		t.Fatalf("unregistered peer reserved background resources: %+v", usage)
	}
	register(b, 2, gateways[0])
	refs, err := b.host.FetchKeyRevealInventory(ctx, gateways[0].ID, 0)
	if err != nil || len(refs) != 1 || refs[0] != items[0] {
		t.Fatalf("bad gateway metadata %v: %v", refs, err)
	}
	start := func(s *service) {
		worker, stop := context.WithCancel(ctx)
		s.startKeyReveals(worker, false)
		t.Cleanup(func() { stop(); s.workers.Wait() })
	}
	wait := func(message string, ready func() bool) {
		t.Helper()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for !ready() {
			select {
			case <-ctx.Done():
				t.Fatal(message, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	start(b)
	b.host.Handle(p2p.AnnounceKeyReveals, func(peer.ID, []byte) ([]byte, error) { return nil, nil })
	wait("lagging sequencer did not scan past the reveal", laggedScan.Load)
	if len(badReplies) != 2 || entry(b) {
		t.Fatal("lagging sequencer fetched or queued a body")
	}
	install(b, 0)
	wait("connected sequencer did not resume body retrieval after catch-up", func() bool { return badEmpty.Load() > 0 })
	if entry(b) {
		t.Fatal("sequencer admitted an invalid PoP or a body with the wrong size")
	}
	start(good)
	start(a)
	register(a, 1, gateways[1])
	// Isolate live announcements on the first hop. On the second hop the
	// receiver joins the healthy gateway after admission and uses inventory.
	a.host.Handle(p2p.KeyRevealInventory, func(peer.ID, []byte) ([]byte, error) { return nil, nil })
	wait("sequencer did not identify the surviving gateway", func() bool { return len(a.keyRevealPeers(false)) == 1 })
	if ok, err := (keyRevealRPC{a}).SubmitKeyPreimage(revealRaw); err != nil || !ok {
		t.Fatalf("sequencer RPC submission: %v", err)
	}
	wait("gateway did not fetch the announced reveal", func() bool { return entry(good) })
	register(b, 2, gateways[1])
	wait("late sequencer did not fetch the inventoried reveal", func() bool { return entry(b) })
	if len(b.host.Network().ConnsToPeer(gateways[0].ID)) == 0 {
		t.Fatal("faulty gateway disconnected before checking source fallback")
	}
	if err := bad.host.Close(); err != nil {
		t.Fatal(err)
	}
	good.host.Handle(p2p.KeyRevealsByRequest, func(peer.ID, []byte) ([]byte, error) {
		served.Add(1)
		return nil, nil
	})
	if _, err := b.pullKeyReveals(ctx, gateways[1].ID, refs); err != nil {
		t.Fatal(err)
	}
	if served.Load() != 0 {
		t.Fatal("already admitted reveal generated a body request")
	}
	install(good, 1)
	if refs, err := b.host.FetchKeyRevealInventory(ctx, gateways[1].ID, 0); err != nil || len(refs) != 0 {
		t.Fatalf("served terminal inventory %v: %v", refs, err)
	}
	auth := a.node.RouteAuthority()
	auth.Instance[0] ^= 1
	key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := p2p.NewPublic(key, auth, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreign.Close() }()
	if err := foreign.Connect(ctx, gateways[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := foreign.FetchKeyRevealInventory(ctx, gateways[1].ID, 0); err == nil || !strings.Contains(err.Error(), "protocols not supported") {
		t.Fatalf("cross-instance inventory must fail protocol negotiation: %v", err)
	}
}
