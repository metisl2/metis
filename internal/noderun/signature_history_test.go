package noderun

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/proofverify"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/snapshot"
	"github.com/metisl2/metis/storage"
)

type historyFixtureVerifier struct {
	journal protocol.SignaturePublicValues
}

func (v historyFixtureVerifier) Verify(_ context.Context, j protocol.SignaturePublicValues, a *protocol.ProofArtifact) error {
	if v.journal != j || !bytes.Equal(a.Proof, []byte{9}) {
		return errors.New("unrecognized fixture")
	}
	return nil
}

func TestMixedPublicHistory(t *testing.T) {
	t.Chdir("../..")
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
	advance := func(want uint64) {
		t.Helper()
		ok, err := local.refreshPublicHistory(ctx, remote.host.ID())
		if err != nil || !ok || local.node.Head().H != want {
			t.Fatalf("sync H%d: got H%d, %v", want, local.node.Head().H, err)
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
	mirror := serviceAtGenesis(t, "spec/genesis", "")
	if err := mirror.host.Connect(ctx, peer.AddrInfo{ID: local.host.ID(), Addrs: local.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	mirror.proofConfig, mirror.proofVerifier = local.proofConfig, local.proofVerifier
	if err := mirror.syncSignatureRange(ctx, local.host.ID()); err != nil || mirror.node.Head() != local.node.Head() {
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
	f.Head, err = remote.node.Records().InstalledHeadAt(3)
	if err != nil {
		t.Fatal(err)
	}
	parent := protocol.FinalizedRange{ID: common.Hash{2}, RegisteredID: common.Hash{4}, Head: local.node.Head(), Outbox: &protocol.OutboxCheckpoint{}}
	view := protocol.SettlementView{Network: j.NetworkInstanceID, Genesis: local.image.Commitments.GenesisBlockID, Instance: id, Finalized: &f.Head, FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{parent, f}}
	if err := local.node.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	wrong := m
	wrong.ReplayCommitment[0] ^= 1
	if err := local.node.InstallFinalizedRange(ctx, da.SettledManifests{wrong}, nil); err == nil || local.node.Head() != parent.Head || local.node.Halted() {
		t.Fatalf("unmatched manifest changed history: %v", err)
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
	cursor, err := local.replayArchive(ctx, mirror.host.ID(), local.node.History().GenesisArchiveCursor(), 2)
	if err != nil || cursor.Head != mirror.node.Head() {
		t.Fatal("proof-only witness archive", err)
	}
	if _, err := local.recoverArchiveRange(ctx, mirror.host.ID(), snapshot.Trust{}, false, cursor.Head); err != nil {
		t.Fatal("proof-only recovery workspace", err)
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
	if err := local.node.PublishSettlement(view); err != nil {
		t.Fatal(err)
	}
	for _, batch := range []struct {
		m da.BatchManifest
		f protocol.FinalizedRange
	}{{first, parent}, {m, f}} {
		if err := local.node.InstallFinalizedRange(ctx, da.SettledManifests{batch.m}, nil); err != nil {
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
	stale := serviceAtGenesis(t, "spec/genesis", "")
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
	if err := stale.syncSignatureRange(ctx, gateway.ID); err != nil || stale.node.Head() != parent.Head {
		t.Fatalf("stale signer could not replay proof-backed history through the Full Gateway: %v", err)
	}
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

func TestProofHistoryPublicKeys(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	native := serviceAtGenesis(t, "spec/genesis", HistoryArchive)
	source := serviceAtGenesis(t, "spec/genesis", HistoryArchive)
	keyPeer := serviceAtGenesis(t, "spec/genesis", HistoryArchive)
	client := serviceAtGenesis(t, "spec/genesis", HistoryFull)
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
	var fixture struct {
		Steps []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(z).Decode(&fixture); err != nil {
		t.Fatal(err)
	}
	for _, step := range fixture.Steps[:2] {
		if err := native.node.Import(ctx, step.Record); err != nil {
			t.Fatal(err)
		}
	}
	if err := source.node.Import(ctx, fixture.Steps[0].Record); err != nil {
		t.Fatal(err)
	}
	rotated, err := protocol.DecodeRecord(fixture.Steps[1].Record)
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
}

func TestFinalizedSettlementPeer(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	local, remote := nodes[0], nodes[1]
	if err := remote.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	if err := local.host.Connect(ctx, peer.AddrInfo{ID: remote.host.ID(), Addrs: remote.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	var manifests da.SettledManifests
	for h := uint64(1); h <= 2; h++ {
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
	f := protocol.FinalizedRange{ID: common.Hash{1}, BatchCommitment: commitment, RegisteredID: common.Hash{2}, HistoryVersion: 1, Head: head, Outbox: &box}
	view := protocol.SettlementView{Network: local.image.NetworkInstanceID(), Genesis: local.image.Commitments.GenesisBlockID, Instance: common.Hash{3}, Finalized: &head, FinalizedID: f.ID, FinalizedRecords: []protocol.FinalizedRange{f}}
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
		if err := local.syncFinalizedRange(ctx, remote.host.ID()); err == nil || local.node.Head() != parent {
			t.Fatal("incomplete or unordered peer response advanced history", err)
		}
	}
	offer(manifests)
	if err := local.syncFinalizedRange(ctx, remote.host.ID()); err != nil || local.node.Head() != head {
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
