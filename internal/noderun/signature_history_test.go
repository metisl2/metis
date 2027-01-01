package noderun

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/proofverify"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

func pullPublicPage(s *service, ctx context.Context, id peer.ID) (bool, error) {
	before := s.commonHead()
	err := s.pullStep(ctx, id, before, false, s.refreshPublicHistory)
	return s.commonHead().H > before.H, err
}

type historyFixtureVerifier struct {
	journal protocol.SignaturePublicValues
}

func (v historyFixtureVerifier) Verify(_ context.Context, j protocol.SignaturePublicValues, a *protocol.ProofArtifact) error {
	if v.journal != j || !bytes.Equal(a.Proof, []byte{9}) {
		return errors.New("unrecognized fixture")
	}
	return nil
}

// A pinned RPC reader can still need the coordinator. Keep the read open
// until the range writer is queued, then check that the reader can finish.
func refreshWithPinnedReader(t *testing.T, local *service, source peer.ID) (bool, error) {
	t.Helper()
	view, release, err := local.openRPCState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var advanced bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		advanced, err = pullPublicPage(local, t.Context(), source)
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for local.stateGeneration.TryAcquire(1) {
		local.stateGeneration.Release(1)
		select {
		case <-done:
			release()
			t.Fatalf("range completed while the old generation was pinned: %v", err)
		case <-tick.C:
		}
	}
	if local.mu.TryLock() {
		if local.node.Head() != view.Head() {
			t.Error("range became visible before draining RPC readers")
		}
		local.mu.Unlock()
	} else {
		t.Error("range writer held the coordinator while draining RPC readers")
	}
	release()
	<-done
	return advanced, err
}

func (s *service) pullFinalized(ctx context.Context, id peer.ID) error {
	return s.pullStep(ctx, id, s.commonHead(), false, func(ctx context.Context, step *historyStep) error {
		return s.syncFinalizedRange(ctx, step, s.node.History().FinalizedCandidates(step.parent.H))
	})
}

func TestMixedPublicHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	local, remote := nodes[0], nodes[1]
	src := unpackHistory(t, "consensus")
	if err := remote.bootstrap(ctx, src, 4); err != nil {
		t.Fatal(err)
	}
	remote.host.Handle(p2p.HeadersByRange, remote.headerExchange().ServeRange)
	if err := local.host.Connect(ctx, peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	id := common.Hash{1}
	schedule := remote.image.Schedule
	j, err := da.InstalledSignatureJournal(ctx, 1, 2, 1, schedule, remote.node.Records())
	if err != nil {
		t.Fatal(err)
	}
	a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: []byte{9}}
	local.proofConfig = proofverify.SignatureRoutes{{NetworkInstanceID: j.NetworkInstanceID, ProtocolVersion: j.ProtocolVersion, SignatureProofVersion: 1, ProgramID: id, VerifyingKeyID: id, FormatID: id, MaxProofBytes: 1}}
	local.proofVerifier = historyFixtureVerifier{j}
	if err := remote.node.InstallSignatureRange(ctx, local.proofVerifier, &a, nil); err != nil {
		t.Fatal(err)
	}
	local.historyWake, local.signatureWake = make(chan struct{}, 1), make(chan struct{}, 1)
	advance := func(want uint64) {
		t.Helper()
		raw, err := remote.node.Records().InstalledRecord(want)
		if err != nil {
			t.Fatal(err)
		}
		record, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := local.node.PublicPlan(record.Open.PublicationPlan)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := protocol.SigningDigest(protocol.OpenSigning, &record.Open)
		if err != nil {
			t.Fatal(err)
		}
		open := protocol.PublicAuction{Open: record.Open, OpenSignature: alternateValidatorSignature(t, digest), Plan: plan}
		ref, err := p2p.AuctionReference(&open)
		if err != nil {
			t.Fatal(err)
		}
		if err := local.cacheAuction(ref, &open); err != nil || len(local.active.Inventory(want).Refs) != 1 {
			t.Fatalf("cache live H%d Open: %v", want, err)
		}
		var ok bool
		if want == 2 || want == 3 {
			ok, err = refreshWithPinnedReader(t, local, remote.host.ID())
		} else {
			ok, err = pullPublicPage(local, ctx, remote.host.ID())
		}
		if err != nil || !ok || local.node.Head().H != want {
			t.Fatalf("sync H%d: got H%d, %v", want, local.node.Head().H, err)
		}
		if len(local.active.Inventory(want).Refs) != 0 || local.active.Read(ref) != nil {
			t.Errorf("H%d auction still active after installation", want)
		}
		for _, ch := range []chan struct{}{local.historyWake, local.signatureWake} {
			select {
			case <-ch:
			default:
				t.Errorf("missing H%d maintenance wake", want)
			}
		}
	}
	advance(2)
	proofID, err := a.ID()
	if err != nil {
		t.Fatal(err)
	}
	page, err := remote.host.HistoryAvailability(ctx, local.host.ID(), p2p.AvailabilityRequest{Height: 2})
	if err != nil || page.SignatureRange != (protocol.HistoryEvidenceRange{Start: 1, End: 2, ID: proofID}) || page.HasRawSignatures || page.FinalizedRange != (protocol.HistoryEvidenceRange{}) {
		t.Fatalf("proof-only coverage: %+v, %v", page, err)
	}
	if _, err := local.node.Records().InstalledRecord(2); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatalf("proof suffix has raw signatures: %v", err)
	}
	// A second observer can fetch the proof, replay and witness directly from a proof-only height.
	mirror := serviceAtGenesis(t, testGenesis, "")
	if err := mirror.host.Connect(ctx, peer.AddrInfo{ID: local.host.ID(), Addrs: local.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	mirror.proofConfig, mirror.proofVerifier = local.proofConfig, local.proofVerifier
	if err := mirror.pullStep(ctx, local.host.ID(), mirror.commonHead(), false, mirror.syncSignatureRange); err != nil || mirror.node.Head() != local.node.Head() {
		t.Fatalf("proof-only archive: %v", err)
	}

	raw, err := remote.node.Records().InstalledRecord(3)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := da.BuildBatch([][]byte{raw}, schedule)
	if err != nil {
		t.Fatal(err)
	}
	// The Accepted record carries the commitment to the settled Batches, not a Batch's ID.
	batch, err := da.SettledManifests{m}.ID()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := m.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	remote.retention.FinalityEvidence = t.TempDir()
	if err := os.WriteFile(filepath.Join(remote.retention.FinalityEvidence, batch.Hex()+".manifest.abi"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	f := protocol.FinalizedRange{ID: common.Hash{3}, BatchCommitment: batch, RegisteredID: common.Hash{4}, Outbox: &protocol.OutboxCheckpoint{}}
	observed, err := remote.node.Records().InstalledHeadAt(3)
	if err != nil {
		t.Fatal(err)
	}
	f.Head = observed.BlockAnchor()
	parentHead := local.node.Head()
	parent := protocol.FinalizedRange{ID: common.Hash{2}, RegisteredID: common.Hash{4}, Head: parentHead.BlockAnchor(), Outbox: &protocol.OutboxCheckpoint{}}
	view := protocol.SettlementFacts{Network: j.NetworkInstanceID, Genesis: local.image.Commitments.GenesisBlockID, Instance: id, Finalized: &f.Head, FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{parent, f}}
	local.mu.VerifyFinality = fixtureFinality
	if err := local.node.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	t.Run("SigningConflict", func(t *testing.T) {
		testSigningConflict(t, local, remote, view)
	})
	wrong := m
	wrong.ReplayCommitment[0] ^= 1
	if err := local.node.InstallFinalizedRange(ctx, da.SettledManifests{wrong}, nil, false); err == nil || local.node.Head() != parentHead || local.node.Halted() {
		t.Fatalf("unmatched manifest changed history: %v", err)
	}
	// A well-formed local file can still be for a different commitment or
	// height. Neither failure should mask the next usable candidate.
	local.retention.FinalityEvidence = t.TempDir()
	badID, badEnd := f, f
	badID.BatchCommitment = common.Hash{9}
	badEnd.Head.H++
	if err := os.WriteFile(filepath.Join(local.retention.FinalityEvidence, badID.BatchCommitment.Hex()+".manifest.abi"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		candidates []protocol.FinalizedRange
		want       string
	}{
		{nil, p2p.ErrMissingHistory.Error()},
		{[]protocol.FinalizedRange{badID}, "commitment mismatch"},
		{[]protocol.FinalizedRange{badID, badEnd}, "range H3-H3"},
	} {
		err := local.pullStep(ctx, remote.host.ID(), parentHead, false, func(ctx context.Context, step *historyStep) error {
			return local.syncFinalizedRange(ctx, step, tc.candidates)
		})
		if !errors.Is(err, p2p.ErrMissingHistory) || !strings.Contains(err.Error(), tc.want) || local.commonHead() != parentHead {
			t.Errorf("exhausted candidates, want %q with unchanged head, got %v", tc.want, err)
		}
	}
	advance(3)
	page, err = remote.host.HistoryAvailability(ctx, local.host.ID(), p2p.AvailabilityRequest{Height: 3})
	if err != nil || page.FinalizedRange != (protocol.HistoryEvidenceRange{Start: 3, End: 3, ID: batch}) || page.HasRawSignatures || page.SignatureRange != (protocol.HistoryEvidenceRange{}) {
		t.Fatalf("finalized coverage: %+v, %v", page, err)
	}
	if _, err := local.node.Records().InstalledRecord(3); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatalf("expected finalized evidence installation: %v", err)
	}
	advance(4)
	if local.node.Head() != remote.node.Head() {
		t.Fatal("mixed history differs from native replay")
	}
	if _, err := local.node.Records().InstalledRecord(4); err != nil {
		t.Fatal(err)
	}
	// Archive verification consumes the peer's proof and its independent execution witness.
	mirror.handlers(ctx, true)
	if err := local.host.Connect(ctx, peer.AddrInfo{ID: mirror.host.ID(), Addrs: mirror.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	// The bundle alone cannot authenticate a proof-only height.
	history := mirror.node.History()
	mirror.history.ServeSignatureEvidence(func(uint64) (*protocol.ProofArtifact, error) {
		return nil, errors.New("interrupt archive proof")
	}, history.EvidenceCoverage)
	if _, err := local.replayArchive(ctx, mirror.host.ID(), local.node.History().GenesisArchiveCursor(), 2); !errors.Is(err, errArchiveUnavailable) || !p2p.HistoryInterrupted(err) {
		t.Fatalf("interrupted archive proof: %v", err)
	}
	mirror.history.ServeSignatureEvidence(history.SignatureEvidence, history.EvidenceCoverage)
	cursor, err := local.replayArchive(ctx, mirror.host.ID(), local.node.History().GenesisArchiveCursor(), 2)
	if err != nil || cursor.Head != mirror.node.Head() {
		t.Fatal("proof-only witness archive", err)
	}
	if _, err := local.recoverArchiveRange(ctx, mirror.host.ID(), snapshot.Trust{}, false, cursor.Head); err != nil {
		t.Fatal("proof-only recovery workspace", err)
	}
	// A later valid candidate in the same step supersedes the diagnostic.
	mirror.mu.VerifyFinality = fixtureFinality
	if err := mirror.node.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	err = mirror.pullStep(ctx, local.host.ID(), parentHead, false, func(ctx context.Context, step *historyStep) error {
		return mirror.syncFinalizedRange(ctx, step, []protocol.FinalizedRange{badEnd, f})
	})
	if err != nil || mirror.commonHead() != observed {
		t.Fatal("failed to use the next finalized candidate", err)
	}
	var prefix [][]byte
	for h := uint64(1); h <= 2; h++ {
		raw, err := remote.node.Records().InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		prefix = append(prefix, raw)
	}
	first, _, err := da.BuildBatch(prefix, schedule)
	if err != nil {
		t.Fatal(err)
	}
	parent.BatchCommitment, err = da.SettledManifests{first}.ID()
	if err != nil {
		t.Fatal(err)
	}
	view.FinalizedRecords = []protocol.FinalizedRange{parent, f}
	local.mu.VerifyFinality = fixtureFinality
	if err := local.node.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	for _, batch := range []struct {
		m da.BatchManifest
		f protocol.FinalizedRange
	}{{first, parent}, {m, f}} {
		if err := local.node.InstallFinalizedRange(ctx, da.SettledManifests{batch.m}, nil, false); err != nil {
			t.Fatal(err)
		}
		coverage, err := da.VerifyRecoveryPair([]da.RecoveryArchive{{FailureDomain: "east", Root: t.TempDir()}, {FailureDomain: "west", Root: t.TempDir()}}, batch.f, func(da.RecoveryArchive) (da.SettledManifests, error) { return da.SettledManifests{batch.m}, nil })
		if err != nil {
			t.Fatal(err)
		}
		if err := local.node.PruneSignatureBatch(ctx, coverage, 1); err != nil {
			t.Fatal(err)
		}
	}
	progress, err := local.node.SignatureProgress()
	if err != nil || progress.Through != 3 || progress.RemovedSidecars != 1 {
		t.Fatal("proof-only heights counted as deleted", progress, err)
	}

	local.retention.Mode = HistoryFull
	local.archives = []peer.ID{remote.host.ID(), mirror.host.ID()}
	local.handlers(ctx, true)
	if _, err := local.pruneWitnesses(ctx, 1, 2); err != nil {
		t.Fatalf("Full Gateway could not independently verify its two Archives: %v", err)
	}
	stale := serviceAtGenesis(t, testGenesis, "")
	stale.proofConfig, stale.proofVerifier = local.proofConfig, local.proofVerifier
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	stale.signer, err = testkeys.Open(t.TempDir(), key, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stale.signer.Close() }()
	gateway := peer.AddrInfo{ID: local.host.ID(), Addrs: local.host.Addrs()}
	if err := stale.host.Connect(ctx, gateway); err != nil {
		t.Fatal(err)
	}
	if _, err := stale.host.FetchBundle(ctx, gateway.ID, 1); err == nil {
		t.Fatal("Gateway offered a relayed Witness as independently stored history")
	}
	if err := stale.pullStep(ctx, gateway.ID, stale.commonHead(), false, stale.syncSignatureRange); err != nil || stale.node.Head() != parentHead {
		t.Fatalf("stale signer could not replay proof-backed history through the Full Gateway: %v", err)
	}
	stale.mu.VerifyFinality = fixtureFinality
	if err := stale.node.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	if err := stale.synchronize(ctx, gateway, false); err != nil || stale.node.Head() != local.node.Head() {
		t.Fatalf("signer did not catch up through finalized and signed successors: %v", err)
	}
	if err := stale.node.CheckSigningHistory(stale.signer); err != nil {
		t.Fatalf("signer could not resume after proof-backed synchronization: %v", err)
	}
}

// Use the relay ACL of the fixture host to observe its cached authority.
// The validator journal signed a different Selection at the installed H1.
func testSigningConflict(t *testing.T, client, remote *service, view protocol.SettlementFacts) {
	other := serviceAtGenesis(t, testGenesis, "")
	anchor := other.image.Anchor()
	facts := l1source.ArchivedFacts{anchor.Finality: anchor}
	v, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = v.Close() }()
	seq, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 2).Private, facts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = seq.Close() }()
	clock := nativeSigningClock(other.node.Head().Time)
	if _, err := other.node.Produce(t.Context(), &clock, v, seq, protocol.Quote{BidGwei: 10}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"signature", "finalized", "prune"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			local := archivedServices(t, "consensus")[0]
			if path == "finalized" {
				if err := local.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
					t.Fatal(err)
				}
				local.mu.VerifyFinality = fixtureFinality
				if err := local.node.PublishSettlement(view); err != nil {
					t.Fatal(err)
				}
			}
			local.role, local.signer = ValidatorRole, v
			local.proofConfig, local.proofVerifier = client.proofConfig, client.proofVerifier
			route, err := local.node.RouteAuthority().Sign(ctx, v, protocol.ValidatorRoute(), []byte(other.host.ID()), wallClock{}.Now())
			if err != nil {
				t.Fatal(err)
			}
			g := peer.AddrInfo{ID: local.host.ID(), Addrs: local.host.Addrs()}
			if err := (p2p.Reservations{}).Ensure(ctx, other.host, g, route); err != nil || !local.host.AllowReserve(other.host.ID(), nil) {
				t.Fatal("expected active route", err)
			}
			before := local.commonHead()
			if err := local.host.Connect(ctx, peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}); err != nil {
				t.Fatal(err)
			}
			switch path {
			case "signature":
				err = local.pullStep(ctx, remote.host.ID(), local.commonHead(), false, local.syncSignatureRange)
			case "finalized":
				err = local.pullFinalized(ctx, remote.host.ID())
			case "prune":
				local.mu.Lock()
				err = local.checkSignatureDuties(da.RecoveryCoverage{})
				local.mu.Unlock()
			}
			if !errors.Is(err, consensus.ErrSafetyHalt) || !local.node.History().Halted() || local.commonHead() != before {
				t.Fatalf("journal conflict at H%d: %v", before.H, err)
			}
			if local.host.AllowReserve(other.host.ID(), nil) {
				t.Error("halted validator still authorizes the previously registered route")
			}
		})
	}
}

func TestProofHistoryPublicKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	native := serviceAtGenesis(t, testGenesis, HistoryArchive)
	source := serviceAtGenesis(t, testGenesis, HistoryArchive)
	keyPeer := serviceAtGenesis(t, testGenesis, HistoryArchive)
	client := serviceAtGenesis(t, testGenesis, HistoryFull)
	records := testarchive.Records(t, validatorRotationHistory)
	for _, raw := range records[:2] {
		if err := native.node.Import(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := source.node.Import(ctx, records[0]); err != nil {
		t.Fatal(err)
	}
	rotated, err := protocol.DecodeRecord(records[1])
	if err != nil {
		t.Fatal(err)
	}
	keys := make(map[protocol.Hash]protocol.SigningKey)
	for _, sidecar := range rotated.KeyRevealWitnesses {
		keys[sidecar.Reveal.KeyID] = protocol.SigningKey{Algorithm: sidecar.Reveal.Algorithm, PublicKey: sidecar.PublicKey}
	}
	id := common.Hash{1}
	j, err := da.InstalledSignatureJournal(ctx, 2, 2, 1, native.image.Schedule, native.node.Records())
	if err != nil {
		t.Fatal(err)
	}
	a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: []byte{9}}
	v := historyFixtureVerifier{j}
	if err := source.node.InstallSignatureRange(ctx, v, &a, func(h uint64) (metisnode.EvidenceHeight, error) {
		b, err := native.node.ExportBundle(h)
		if err != nil {
			return metisnode.EvidenceHeight{}, err
		}
		r, err := native.node.Records().InstalledReplay(h)
		return metisnode.EvidenceHeight{Record: r, Source: b.Source, Witness: b.Witness, Keys: keys}, err
	}); err != nil {
		t.Fatal(err)
	}
	source.host.Update(source.node.RouteAuthority())
	source.handlers(ctx, false)
	source.host.ServePublicKeys(ctx, true, func(protocol.KeyRecord) ([]byte, error) { return []byte("substituted opening"), nil })
	keyPeer.host.ServePublicKeys(ctx, true, native.node.History().PublicKey)
	client.proofConfig = proofverify.SignatureRoutes{{NetworkInstanceID: j.NetworkInstanceID, ProtocolVersion: j.ProtocolVersion, SignatureProofVersion: 1, ProgramID: id, VerifyingKeyID: id, FormatID: id, MaxProofBytes: 1}}
	client.proofVerifier = v
	accept := func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
		return pubsub.ValidationAccept
	}
	mesh, err := client.host.JoinPublic(ctx, nil, accept, accept, accept)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mesh.Routing.Close() }()
	sourcePeer := peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()}
	if err := client.host.Connect(ctx, sourcePeer); err != nil {
		t.Fatal(err)
	}
	replay, err := rotated.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.fetchRangeKeys(ctx, client.node.History(), []peer.ID{sourcePeer.ID}, &replay); !errors.Is(err, protocol.ErrPublicKeyUnavailable) {
		t.Fatal("accepted substituted opening", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := client.fetchRangeKeys(canceled, client.node.History(), []peer.ID{sourcePeer.ID}, &replay); !errors.Is(err, context.Canceled) {
		t.Fatal("lost key lookup cancellation", err)
	}
	if err := client.host.Connect(ctx, peer.AddrInfo{ID: keyPeer.host.ID(), Addrs: keyPeer.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	if err := client.synchronize(ctx, sourcePeer, false); err != nil || client.node.Head() != native.node.Head() {
		t.Fatal("proof-only key failover", err)
	}
	for _, sidecar := range rotated.KeyRevealWitnesses {
		key, err := client.node.PublicKey(protocol.KeyRecord{Algorithm: sidecar.Reveal.Algorithm, KeyID: sidecar.Reveal.KeyID})
		if err != nil || !bytes.Equal(key, sidecar.PublicKey) {
			t.Fatal("missing historical opening", err)
		}
		if _, ok := client.node.KeyRevealSidecar(sidecar.Reveal); ok {
			t.Fatal("proof receiver retained raw PoP")
		}
	}
	if _, err := client.node.Records().InstalledRecord(2); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("proof receiver got signed record", err)
	}

	// State rotation must recover the keys from this Archive alone, even
	// though the live node already obtained them from a different peer.
	recovery, err := openNodeImage(ctx, t.TempDir(), client.image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = recovery.node.Close() }()
	if err := recovery.node.Import(ctx, records[0]); err != nil {
		t.Fatal(err)
	}
	parent := recovery.node.Head()
	restore := func() error { return client.restoreArchiveHeight(ctx, sourcePeer.ID, recovery.node) }
	if err := restore(); !errors.Is(err, protocol.ErrPublicKeyUnavailable) || errors.Is(err, errArchiveUnavailable) || recovery.node.Head() != parent {
		t.Fatalf("substituted archive key at H%d: %v", recovery.node.Head().H, err)
	}
	source.host.Handle(p2p.PublicKeysByID, func(peer.ID, []byte) ([]byte, error) {
		return nil, errors.New("interrupt archive key response")
	})
	if err := restore(); !errors.Is(err, errArchiveUnavailable) || !p2p.HistoryInterrupted(err) || recovery.node.Head() != parent {
		t.Fatalf("interrupted archive key at H%d: %v", recovery.node.Head().H, err)
	}
	source.host.ServePublicKeys(ctx, true, native.node.History().PublicKey)
	if err := restore(); err != nil || recovery.node.Head() != native.node.Head() {
		t.Fatalf("archive key retry at H%d: %v", recovery.node.Head().H, err)
	}
}

func TestFinalizedSettlementPeer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	local, remote := nodes[0], nodes[1]
	if err := remote.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	if err := local.host.Connect(ctx, peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	manifests, view := finalizedBatches(t, remote)
	commitment := view.FinalizedRecords[0].BatchCommitment
	head := remote.node.Head()
	local.mu.VerifyFinality = fixtureFinality
	if err := local.node.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	remote.retention.FinalityEvidence = t.TempDir()
	path := filepath.Join(remote.retention.FinalityEvidence, commitment.Hex()+".manifest.abi")
	offer := func(group da.SettledManifests) {
		t.Helper()
		raw, err := group.ABIEncode()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	parent := local.node.Head()
	for _, bad := range []da.SettledManifests{manifests[:1], {manifests[1], manifests[0]}} {
		offer(bad)
		if err := local.pullFinalized(ctx, remote.host.ID()); err == nil || local.node.Head() != parent {
			t.Fatal("incomplete or unordered peer response advanced history", err)
		}
	}
	offer(manifests)
	if err := local.pullFinalized(ctx, remote.host.ID()); err != nil || local.node.Head() != head {
		t.Fatal("complete settlement download", err)
	}
	for h := uint64(1); h <= 2; h++ {
		_, coverage, err := local.node.History().EvidenceCoverage(h)
		if err != nil || coverage != (protocol.HistoryEvidenceRange{Start: 1, End: 2, ID: commitment}) {
			t.Fatal("missing complete settlement coverage", h, coverage, err)
		}
	}
	got, err := remote.host.FetchFinalizedManifest(ctx, local.host.ID(), commitment)
	if err != nil || !got.Equal(manifests) {
		t.Fatal("peer did not retain complete Manifest list", err)
	}
}

func finalizedBatches(t *testing.T, remote *service) (da.SettledManifests, protocol.SettlementFacts) {
	t.Helper()
	var manifests da.SettledManifests
	for h := uint64(1); h <= remote.node.Head().H; h++ {
		raw, err := remote.node.Records().InstalledRecord(h)
		if err != nil {
			t.Fatal(err)
		}
		m, _, err := da.BuildBatch([][]byte{raw}, remote.image.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		manifests = append(manifests, m)
	}
	commitment, err := manifests.ID()
	if err != nil {
		t.Fatal(err)
	}
	head := remote.node.Head()
	box, err := remote.node.InstalledOutbox(head)
	if err != nil {
		t.Fatal(err)
	}
	f := protocol.FinalizedRange{ID: common.Hash{1}, BatchCommitment: commitment, RegisteredID: common.Hash{2}, HistoryVersion: 1, Head: head.BlockAnchor(), Outbox: &box}
	view := protocol.SettlementFacts{Network: remote.image.NetworkInstanceID(), Genesis: remote.image.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: new(head.BlockAnchor()), FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}
	return manifests, view
}

func TestFinalizedGatewayWitnessFailover(t *testing.T) {
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus", "consensus")
	gateway, archives := nodes[0], nodes[1:]
	history := unpackHistory(t, "consensus")
	for _, s := range nodes {
		if err := s.bootstrap(ctx, history, 5); err != nil {
			t.Fatal(err)
		}
	}
	connect := func(t *testing.T, from, to *service) {
		t.Helper()
		if err := from.host.Connect(t.Context(), peer.AddrInfo{ID: to.host.ID(), Addrs: to.host.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}
	for _, archive := range archives {
		connect(t, gateway, archive)
		gateway.archives = append(gateway.archives, archive.host.ID())
	}
	gateway.retention.Mode = HistoryFull
	gateway.handlers(ctx, true)
	manifests, view := finalizedBatches(t, gateway)
	gateway.mu.VerifyFinality = fixtureFinality
	if err := gateway.node.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	if err := gateway.node.InstallFinalizedRange(ctx, manifests, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.pruneWitnesses(ctx, 1, 5); err != nil {
		t.Fatal(err)
	}
	// Only one Archive serves a proof-only base. A chunk of the signed
	// representation cannot satisfy the other Manifest, or vice versa.
	for _, tc := range []struct {
		name      string
		proofOnly int
		faults    [2]string
		want      [2]int32
	}{
		{"healthy", 0, [2]string{}, [2]int32{1, 0}},
		{"missing manifest", 0, [2]string{"manifest"}, [2]int32{1, 1}},
		{"missing chunk", 0, [2]string{"chunk"}, [2]int32{1, 1}},
		{"missing signed chunk", 1, [2]string{"chunk"}, [2]int32{1, 1}},
		{"truncated witness", 0, [2]string{"truncated"}, [2]int32{1, 1}},
		{"truncated signed witness", 1, [2]string{"truncated"}, [2]int32{1, 1}},
		{"unavailable standby", 0, [2]string{"", "manifest"}, [2]int32{1, 0}},
		{"both invalid", 0, [2]string{"truncated", "truncated"}, [2]int32{1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests [2]atomic.Int32
			for i, archive := range archives {
				server := archive.host.ServeHistory(func(h uint64) (storage.ReplayBundle, error) {
					b, err := archive.node.ExportBundle(h)
					if h == 5 && err == nil {
						if i == tc.proofOnly {
							b.Record = nil
						}
						if tc.faults[i] == "truncated" {
							b.Witness = b.Witness[:len(b.Witness)-1]
						}
					}
					return b, err
				})
				archive.host.Handle(p2p.History, func(id peer.ID, raw []byte) ([]byte, error) {
					var h uint64
					if err := p2p.Decode(raw, &h); err != nil {
						return nil, err
					}
					if h == 5 {
						requests[i].Add(1)
						if tc.faults[i] == "manifest" {
							return nil, p2p.ErrMissingWitness
						}
					}
					return server.Manifest(id, raw)
				})
				if tc.faults[i] == "chunk" {
					archive.host.Handle(p2p.Chunk, func(id peer.ID, raw []byte) ([]byte, error) {
						var q p2p.ChunkRequest
						if err := p2p.Decode(raw, &q); err != nil || q.Height == 5 {
							return nil, p2p.ErrMissingWitness
						}
						return server.Chunk(id, raw)
					})
				}
			}
			client := serviceAtGenesis(t, testGenesis, "")
			// Exercise the same validation without a relay, with deterministic
			// order independent of discovery or response latency.
			if tc.name == "truncated witness" || tc.name == "both invalid" {
				var peers p2p.EvidenceSources
				for _, a := range archives {
					connect(t, client, a)
					peers.Witnesses = append(peers.Witnesses, a.host.ID())
				}
				view := gateway.node.History()
				parent, err := view.ArchiveCursorAt(t.Context(), 4)
				if err != nil {
					t.Fatal(err)
				}
				record, err := view.Records().InstalledReplay(5)
				if err != nil {
					t.Fatal(err)
				}
				next, err := client.fetchEvidenceWitness(t.Context(), peers, view, parent, &metisnode.EvidenceHeight{Record: record})
				if requests[0].Swap(0) != 1 || requests[1].Swap(0) != 1 || (tc.name == "both invalid" && (err == nil || next.Head != parent.Head)) || (tc.name != "both invalid" && (err != nil || next.Head != gateway.commonHead())) {
					t.Fatal("direct failover", err, next.Head)
				}
				client = serviceAtGenesis(t, testGenesis, "")
			}
			client.mu.VerifyFinality = fixtureFinality
			if err := client.node.PublishSettlement(view); err != nil {
				t.Fatal(err)
			}
			connect(t, client, gateway)
			parent := client.commonHead()
			err := client.pullFinalized(t.Context(), gateway.host.ID())
			got := [2]int32{requests[0].Load(), requests[1].Load()}
			bothFailed := tc.faults[0] != "" && tc.faults[1] != ""
			if got != tc.want || client.node.Halted() || (err != nil) != bothFailed {
				t.Fatalf("H%d, manifests %v, halted %t: %v", client.commonHead().H, got, client.node.Halted(), err)
			}
			if bothFailed {
				if client.commonHead() != parent {
					t.Fatal("failed preflight published a partial range")
				}
			} else if client.commonHead() != gateway.commonHead() {
				t.Fatal("recovered head differs from signed history")
			}
		})
	}
}

// Synthetic L1 facts isolate the installation and transport tests.
// Live archive tests use the native verifier and actual registered proofs.
func fixtureFinality(o *publication.NativeOpening, img *genesis.Image, instance common.Hash, f protocol.FinalizedRange, first da.BatchManifest) (bool, error) {
	if o != nil || f.ProofConfigHash != (common.Hash{}) || instance == (common.Hash{}) || first.NetworkInstanceID != img.NetworkInstanceID() {
		return false, errors.New("unexpected synthetic settlement")
	}
	return true, nil
}

func TestArchiveIndependentProofFallback(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	client := serviceAtGenesis(t, testGenesis, "")
	check(client.bootstrap(ctx, unpackHistory(t, "consensus"), 2))
	mirror := serviceAtGenesis(t, testGenesis, "")
	id := common.Hash{1}
	j, err := da.InstalledSignatureJournal(ctx, 1, 2, 1, client.image.Schedule, client.node.Records())
	check(err)
	a := protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: []byte{9}}
	client.proofConfig = proofverify.SignatureRoutes{{NetworkInstanceID: j.NetworkInstanceID, ProtocolVersion: j.ProtocolVersion, SignatureProofVersion: 1, ProgramID: id, VerifyingKeyID: id, FormatID: id, MaxProofBytes: 1}}
	client.proofVerifier = historyFixtureVerifier{j}
	load := func(h uint64) (metisnode.EvidenceHeight, error) {
		r, err := client.node.Records().InstalledReplay(h)
		check(err)
		b, err := client.node.ExportBundle(h)
		check(err)
		return metisnode.EvidenceHeight{Record: r, Witness: b.Witness, Source: b.Source}, nil
	}
	check(mirror.node.InstallSignatureRange(ctx, client.proofVerifier, &a, load))
	mirror.handlers(ctx, true)
	addr := peer.AddrInfo{ID: mirror.host.ID(), Addrs: mirror.host.Addrs()}
	check(client.host.Connect(ctx, addr))
	verify := func() error {
		cur, err := client.replayArchive(ctx, addr.ID, client.node.History().GenesisArchiveCursor(), 2)
		if err == nil && cur.Head != client.node.Head() {
			t.Fatal("incorrect head")
		}
		return err
	}
	check(verify())
	manifests, view := finalizedBatches(t, client)
	t.Run("observer reconciles after proof audit", func(t *testing.T) {
		observer := serviceAtGenesis(t, testGenesis, "")
		observer.proofConfig, observer.proofVerifier = client.proofConfig, client.proofVerifier
		observer.mu.VerifyFinality = func(o *publication.NativeOpening, img *genesis.Image, instance common.Hash, f protocol.FinalizedRange, first da.BatchManifest) (bool, error) {
			_, err := fixtureFinality(o, img, instance, f, first)
			return false, err
		}
		if err := observer.node.PublishSettlement(view); err != nil {
			t.Fatal(err)
		}
		if err := observer.node.InstallFinalizedRange(ctx, manifests, load, false); err != nil {
			t.Fatal(err)
		}
		if err := observer.host.Connect(ctx, addr); err != nil {
			t.Fatal(err)
		}
		cur, err := observer.replayArchive(ctx, addr.ID, observer.node.History().GenesisArchiveCursor(), 2)
		if err != nil || cur.Head != client.node.Head() || observer.node.Head() != cur.Head {
			t.Fatal("audit changed the observer head", err)
		}
		proof, err := observer.node.History().SignatureEvidence(1)
		if err != nil || proof == nil || observer.proofVerifier.Verify(ctx, j, proof) != nil {
			t.Fatal("missing audited proof", err)
		}
		openWitnessValidator(t, observer)
		if err := observer.node.CheckSigningHistory(observer.signer); err != nil || observer.signer.RetiredThrough() != 0 {
			t.Fatal("expected reconciliation without retirement", err)
		}
	})
	mirror.mu.VerifyFinality = fixtureFinality
	check(mirror.node.PublishSettlement(view))
	check(mirror.node.InstallFinalizedRange(ctx, manifests, nil, false))
	page, err := client.host.HistoryAvailability(ctx, addr.ID, p2p.AvailabilityRequest{Height: 1})
	check(err)
	if page.HasRawSignatures || page.SignatureRange.Start != 1 || page.FinalizedRange.Start != 1 {
		t.Fatal("missing coverage", page)
	}
	if err := verify(); err != nil {
		t.Errorf("audit after adding second route failed: %v", err)
	}
	var requests atomic.Int32
	mirror.host.ServeFinalizedManifests(func(common.Hash) ([]byte, error) {
		requests.Add(1)
		return nil, p2p.ErrMissingHistory
	})
	if err := verify(); err != nil || requests.Load() != 0 {
		t.Errorf("audit without local finality requested %d unavailable Manifests: %v", requests.Load(), err)
	}
	check(client.node.PublishSettlement(view))
	if err := verify(); err != nil || requests.Load() == 0 {
		t.Errorf("missing peer Manifest blocked independent proof: %v", err)
	}
}
