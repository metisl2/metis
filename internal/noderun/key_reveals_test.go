package noderun

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/mldsa"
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

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testkeys"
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
	if len(rotated.KeyRevealWitnesses) != len(input.KeyReveals) || rotated.KeyRevealWitnesses[0].Reveal != input.KeyReveals[0] {
		t.Fatal("signed archive lacks matching detached witness")
	}
	reveal := rotated.KeyRevealWitnesses[0]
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
	register := func(s *service, role protocol.RouteIdentity, seed byte, gateway peer.AddrInfo) {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{seed}, 32))
		if err != nil {
			t.Fatal(err)
		}
		signer, err := testkeys.Open(t.TempDir(), key, l1source.Reference{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = signer.Close() }()
		s.mu.Lock()
		auth := s.node.RouteAuthority()
		s.mu.Unlock()
		route, err := auth.Sign(ctx, signer, role, []byte(s.host.ID()), wallClock{}.Now())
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
		_, ok := s.node.KeyRevealSidecar(reveal.Reveal)
		return ok
	}
	install(a, 0)
	install(good, 0)
	keyRef := protocol.KeyRecord{Algorithm: reveal.Reveal.Algorithm, KeyID: reveal.Reveal.KeyID}
	bad.host.ServePublicKeys(ctx, false, func(protocol.KeyRecord) ([]byte, error) {
		wrongKey := bytes.Clone(reveal.PublicKey)
		wrongKey[0] ^= 1
		return wrongKey, nil
	})
	items := []p2p.KeyRevealAnnouncement{{Reference: reveal.Reveal, Size: uint32(len(revealRaw))}}
	badProof := reveal
	badProof.Proof = bytes.Clone(reveal.Proof)
	badProof.Proof[0] ^= 1
	var served, badEmpty atomic.Uint64
	var laggedScan atomic.Bool
	// The gateway serves various replies under the same valid metadata.
	badReplies := make(chan protocol.KeyRevealSidecar, 2)
	badReplies <- badProof
	short := reveal
	short.Proof = short.Proof[:len(short.Proof)-1]
	badReplies <- short
	bad.host.ServeKeyReveals(ctx, false, func(after protocol.KeyRevealCommitment) []p2p.KeyRevealAnnouncement {
		if protocol.CompareKeyRevealCommitments(after, reveal.Reveal) >= 0 {
			laggedScan.Store(true)
			return nil
		}
		return items
	}, func([]p2p.KeyRevealAnnouncement) []protocol.KeyRevealSidecar {
		select {
		case v := <-badReplies:
			return []protocol.KeyRevealSidecar{v}
		default:
			badEmpty.Add(1)
			return nil
		}
	}, func(peer.ID, []p2p.KeyRevealAnnouncement) {})
	if err := b.host.Connect(ctx, gateways[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := b.host.FetchKeyRevealInventory(ctx, gateways[0].ID, protocol.KeyRevealCommitment{}); err == nil {
		t.Fatal("unregistered hidden peer received inventory")
	}
	if _, err := b.host.FetchPublicKeys(ctx, gateways[0].ID, []protocol.KeyRecord{keyRef}); err == nil {
		t.Fatal("unregistered hidden peer received public keys")
	}
	if usage := bad.host.BackgroundUsage(); usage.PeakStreams != 0 {
		t.Fatalf("unregistered peer reserved background resources: %+v", usage)
	}
	register(b, protocol.SequencerRoute(1), 3, gateways[0])
	if _, err := b.host.FetchPublicKeys(ctx, gateways[0].ID, []protocol.KeyRecord{keyRef}); err == nil {
		t.Fatal("accepted a substituted public-key preimage")
	}
	refs, err := b.host.FetchKeyRevealInventory(ctx, gateways[0].ID, protocol.KeyRevealCommitment{})
	if err != nil || len(refs) != 1 || refs[0] != items[0] {
		t.Fatalf("bad gateway metadata %v: %v", refs, err)
	}
	start := func(s *service) {
		worker, stop := context.WithCancel(ctx)
		s.servePublicKeys(worker, false)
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
	validator := core()
	register(validator, protocol.ValidatorRoute(), 1, gateways[1])
	validatorRef := good.node.RouteAuthority().Validator
	validatorKeys, err := validator.host.FetchPublicKeys(ctx, gateways[1].ID, []protocol.KeyRecord{validatorRef})
	if err != nil || len(validatorKeys) != 1 || validatorKeys[0].Reference != validatorRef {
		t.Fatalf("registered Validator failed to retrieve its key from the gateway: %v", err)
	}
	if _, err := validator.host.FetchKeyRevealInventory(ctx, gateways[1].ID, protocol.KeyRevealCommitment{}); err == nil {
		t.Fatal("registered Validator was admitted to pending reveal inventory")
	}
	start(a)
	register(a, protocol.SequencerRoute(0), 2, gateways[1])
	// Isolate live announcements on the first hop. On the second hop the
	// receiver joins the healthy gateway after admission and uses inventory.
	a.host.Handle(p2p.KeyRevealInventory, func(peer.ID, []byte) ([]byte, error) { return nil, nil })
	wait("sequencer did not identify the surviving gateway", func() bool { return len(a.keyRevealPeers(false)) == 1 })
	if ok, err := (keyRevealRPC{a}).SubmitKeyPreimage(revealRaw); err != nil || !ok {
		t.Fatalf("sequencer RPC submission: %v", err)
	}
	wait("gateway did not fetch the announced reveal", func() bool { return entry(good) })
	register(b, protocol.SequencerRoute(1), 3, gateways[1])
	wait("late sequencer did not fetch the inventoried reveal", func() bool { return entry(b) })
	if err := b.host.Network().ClosePeer(gateways[1].ID); err != nil {
		t.Fatal(err)
	}
	if len(b.host.Network().ConnsToPeer(gateways[0].ID)) == 0 {
		t.Fatal("faulty gateway disconnected before checking source fallback")
	}
	if err := bad.host.Close(); err != nil {
		t.Fatal(err)
	}

	// Sign the same fixture request again with ML-DSA randomness. Its
	// commitment must have distinct inventory, lookup and cache entries.
	secret, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), common.LeftPadBytes([]byte{6}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(secret.PublicKey().Bytes(), reveal.PublicKey) {
		t.Fatal("fixture H2 must first reveal the successor validator")
	}
	instance := protocol.NetworkInstanceID(rotated.Open.Instance)
	profile, err := genesis.BuildApproved(genesisDir, developmentArtifacts)
	if err != nil {
		t.Fatal(err)
	}
	request := protocol.HubRequest{Sequence: reveal.Reveal.Sequence, Instance: instance, KeyID: reveal.Reveal.KeyID}
	digest := request.ProofDigest(profile.FrozenExecution().Hub)
	newProof, err := secret.Sign(nil, digest[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	alternate, err := protocol.NewKeyRevealSidecar(instance, request.Sequence, reveal.Reveal.Algorithm, reveal.PublicKey, newProof)
	if err != nil || alternate.Reveal == reveal.Reveal {
		t.Fatalf("alternate PoP commitment: %v", err)
	}
	if err := good.admitKeyReveal(alternate); err != nil {
		t.Fatalf("distinct valid PoP admission: %v", err)
	}
	register(b, protocol.SequencerRoute(1), 3, gateways[1])
	wait("reconnected sequencer did not rescan for the missed reveal", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		_, ok := b.node.KeyRevealSidecar(alternate.Reveal)
		return ok
	})
	refs, err = b.host.FetchKeyRevealInventory(ctx, gateways[1].ID, protocol.KeyRevealCommitment{})
	if err != nil || len(refs) != 2 || refs[0].Reference == refs[1].Reference {
		t.Fatalf("alternate PoP inventory: %v, %v", refs, err)
	}
	good.host.Handle(p2p.KeyRevealsByRequest, func(peer.ID, []byte) ([]byte, error) {
		served.Add(1)
		return nil, nil
	})
	if _, err := b.pullKeyReveals(ctx, gateways[1].ID, refs); err != nil {
		t.Fatal(err)
	}
	if served.Load() != 0 {
		t.Fatal("already admitted reveals generated a body request")
	}
	for _, witness := range rotated.KeyRevealWitnesses[1:] {
		if err := good.admitKeyReveal(witness); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range history.Steps[:2] {
		record, err := protocol.DecodeRecord(step.Record)
		if err != nil {
			t.Fatal(err)
		}
		input, err := record.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		if err := validator.node.ApplyAcceptedReplay(ctx, &input); err != nil {
			t.Fatal(err)
		}
	}
	if missing, err := validator.node.History().MissingReplayPublicKeys(); err != nil || len(missing) != len(rotated.KeyRevealWitnesses) {
		t.Fatalf("unsigned restore should need the new registered keys: %v, %v", missing, err)
	}
	recoverCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	validator.recoverReplayPublicKeys(recoverCtx)
	stop()
	if missing, err := validator.node.History().MissingReplayPublicKeys(); err != nil || len(missing) != 0 {
		t.Fatalf("Validator did not recover registered keys from the gateway: %v, %v", missing, err)
	}
	install(good, 1)
	if refs, err := b.host.FetchKeyRevealInventory(ctx, gateways[1].ID, protocol.KeyRevealCommitment{}); err != nil || len(refs) != 0 {
		t.Fatalf("served terminal inventory %v: %v", refs, err)
	}
	missing := keyRef
	missing.KeyID[0] ^= 1
	keys, err := b.host.FetchPublicKeys(ctx, gateways[1].ID, []protocol.KeyRecord{missing, keyRef})
	if err != nil || len(keys) != 1 || keys[0].Reference != keyRef || !bytes.Equal(keys[0].PublicKey, reveal.PublicKey) {
		t.Fatalf("fetch installed public key after PoP eviction: %v", err)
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
	if _, err := foreign.FetchKeyRevealInventory(ctx, gateways[1].ID, protocol.KeyRevealCommitment{}); err == nil || !strings.Contains(err.Error(), "protocols not supported") {
		t.Fatalf("cross-instance inventory must fail protocol negotiation: %v", err)
	}
}
