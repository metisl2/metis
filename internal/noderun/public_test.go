package noderun

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

// The archived Validator uses the 32-byte big-endian seed 1.
func alternateValidatorSignature(t *testing.T, digest protocol.SignDigest) protocol.NativeSignature {
	t.Helper()
	var seed [32]byte
	seed[31] = 1
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed[:])
	if err != nil {
		t.Fatal(err)
	}
	signature, err := key.Sign(rand.Reader, digest[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	return protocol.NativeSignature(signature)
}

func firstRecoveryPacket(t *testing.T, r *protocol.Record, noticeTime uint64, plan []byte) p2p.SelectionPacket {
	t.Helper()
	open, err := protocol.SigningDigest(protocol.OpenSigning, &r.Open)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := protocol.SigningDigest(protocol.SelectionSigning, &r.Selection)
	if err != nil {
		t.Fatal(err)
	}
	notice, err := protocol.NewRecoveryNotice(r.Open, r.Selection, 1, noticeTime)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := protocol.SigningDigest(protocol.NoticeSigning, &notice)
	if err != nil {
		t.Fatal(err)
	}
	return p2p.SelectionPacket{Plan: plan, Record: protocol.AuctionRecord{
		Record: *r, OpenSignature: alternateValidatorSignature(t, open),
		SelectionSignature: alternateValidatorSignature(t, selected),
		Recovery: protocol.DeliveryRecovery{RecoveryRound: 1, Notice: &protocol.SignedRecoveryNotice{
			Notice: notice, OriginalHeightValidatorSignature: alternateValidatorSignature(t, digest),
		}},
	}}
}

func historicalValidatorRoute(t *testing.T, open protocol.Open, id peer.ID) protocol.SignedRoute {
	t.Helper()
	now := wallClock{}.Now()
	route := protocol.RolePeerRecord{
		Instance: open.NetworkInstanceID, Role: protocol.ValidatorRole, KeyID: open.ValidatorKeyID,
		Peer: []byte(id), Issued: now, Expires: now + protocol.RouteLifetimeSeconds,
	}
	digest, err := route.SigningDigest()
	if err != nil {
		t.Fatal(err)
	}
	return protocol.SignedRoute{Record: route, Signature: alternateValidatorSignature(t, protocol.SignDigest(digest))}
}

func TestPublicHistorySources(t *testing.T) {
	t.Chdir("../..")
	local := serviceAtGenesis(t, "spec/genesis", HistoryFull)
	peersAtHeightOne := archivedServices(t, "consensus", "consensus", "normal")
	source := peersAtHeightOne[0]
	id := source.host.ID()
	source.host.Handle(p2p.HeadersByRange, source.headerExchange().ServeRange)
	if err := local.host.Connect(t.Context(), peer.AddrInfo{ID: id, Addrs: source.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	local.syncSources(t.Context(), []peer.ID{id}, newSyncSchedule())
	before := local.node.Head()
	if before != source.node.Head() || local.evidence.FirstSource != id.String() || local.evidence.FirstSourceThrough != 1 {
		t.Fatal("Full did not install H1 from the first source")
	}
	dir := unpackHistory(t, "consensus")
	if err := source.bootstrap(t.Context(), dir, 2); err != nil {
		t.Fatal(err)
	}
	// Each failure uses the normal public range + object service.
	source.host.Handle(p2p.Chunk, func(peer.ID, []byte) ([]byte, error) { return []byte{0}, nil })
	checkStatus := func(want string, head protocol.Head, source peer.ID) {
		t.Helper()
		w := httptest.NewRecorder()
		local.nodeStatus(w, nil)
		var status struct {
			State, Reason string
			Source        peer.ID
			Head          protocol.Head
		}
		if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if status.State != want || status.Head != head || status.Source != source || (want != syncingHistory && status.Reason == "") {
			t.Fatalf("unexpected sync status: %s", w.Body.Bytes())
		}
	}
	check := func() {
		t.Helper()
		local.syncSources(t.Context(), []peer.ID{id}, newSyncSchedule())
		checkStatus(blockedHistory, before, id)
	}
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "full", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	local.metrics = metrics
	source.host.Handle(p2p.HeadersByRange, func(peer.ID, []byte) ([]byte, error) { return []byte{0}, nil })
	local.syncSources(metrics.Context(t.Context()), []peer.ID{id}, newSyncSchedule())
	if testutil.ToFloat64(metrics.Failures.WithLabelValues("invalid_header")) != 1 || testutil.CollectAndCount(metrics.SyncStage) != 1 {
		t.Fatal("missing malformed header fetch observation")
	}
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, family := range families {
		if family.GetName() == "metis_sync_stage_duration_seconds" {
			sample := family.Metric[0]
			found = sample.Label[0].GetValue() == "error" && sample.Label[1].GetValue() == "header_fetch" && sample.GetHistogram().GetSampleCount() == 1
		}
	}
	if !found {
		t.Fatal("expected one failed header fetch")
	}
	source.host.Handle(p2p.HeadersByRange, source.headerExchange().ServeRange)
	check()
	if testutil.ToFloat64(metrics.Failures.WithLabelValues("invalid_bundle")) != 1 {
		t.Fatal("bad chunk was not classified as an invalid bundle")
	}
	source.host.Handle(p2p.Chunk, source.history.Chunk)
	source.host.Handle(p2p.HeadersByRange, func(peer.ID, []byte) ([]byte, error) {
		return protocol.MarshalSSZ(&p2p.HeaderPage{Head: protocol.Head{H: 100}})
	})
	check()
	source.host.Handle(p2p.HeadersByRange, source.headerExchange().ServeRange)
	source.history.ServeSignedReplay(func(uint64) (storage.SignedReplay, error) {
		return source.node.ExportSignedReplay(1)
	})
	check()
	if local.progress.Reason != p2p.ErrInvalidBundle.Error() {
		t.Fatalf("mismatched signed record reason: %s", local.progress.Reason)
	}
	good := peersAtHeightOne[1]
	if err := good.bootstrap(t.Context(), dir, 2); err != nil {
		t.Fatal(err)
	}
	if err := good.node.PruneWitnesses(2, 2); err != nil {
		t.Fatal(err)
	}
	unexpectedArchiveRequest := func(peer.ID, []byte) ([]byte, error) {
		t.Error("ordinary synchronization requested an archive or Witness page")
		return nil, p2p.ErrMissingHistory
	}
	good.host.Handle(p2p.History, unexpectedArchiveRequest)
	good.host.Handle(p2p.WitnessPage, unexpectedArchiveRequest)
	header, err := good.node.Records().SignedHeaderAt(2)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := protocol.SigningDigest(protocol.ResultSigning, &header.Header)
	if err != nil {
		t.Fatal(err)
	}
	signature := alternateValidatorSignature(t, digest)
	good.host.Handle(p2p.HeadersByRange, func(id peer.ID, raw []byte) ([]byte, error) {
		data, err := good.headerExchange().ServeRange(id, raw)
		if err != nil {
			return nil, err
		}
		var page p2p.HeaderPage
		if err = p2p.Decode(data, &page); err != nil {
			return nil, err
		}
		for i := range page.Headers {
			if page.Headers[i].Header == header.Header {
				page.Headers[i].Signature = signature
			}
		}
		return protocol.MarshalSSZ(&page)
	})
	if err := local.host.Connect(t.Context(), peer.AddrInfo{ID: good.host.ID(), Addrs: good.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	local.syncSources(t.Context(), []peer.ID{id, good.host.ID()}, newSyncSchedule())
	checkStatus(syncingHistory, good.node.Head(), good.host.ID())
	if local.evidence.FirstSource != id.String() || local.evidence.FirstSourceThrough != 1 {
		t.Fatal("fallback at H2 changed the uninterrupted first-source prefix")
	}
	fork := peersAtHeightOne[2]
	if err := fork.node.PruneWitnesses(1, 1); err != nil {
		t.Fatal(err)
	}
	fork.host.Handle(p2p.HeadersByRange, fork.headerExchange().ServeRange)
	if err := local.host.Connect(t.Context(), peer.AddrInfo{ID: fork.host.ID(), Addrs: fork.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	local.syncSources(t.Context(), []peer.ID{fork.host.ID(), good.host.ID()}, newSyncSchedule())
	checkStatus(safetyHalt, good.node.Head(), fork.host.ID())

}

func TestSubmitAndInventory(t *testing.T) {
	t.Chdir("../..")
	peersAtHeightOne := archivedServices(t, "consensus", "consensus")
	receiver := peersAtHeightOne[0]
	sender := peersAtHeightOne[1]
	pool, err := txpool.New(receiver.node.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	receiver.pool = pool
	receiver.serveTransactions(t.Context(), true)
	v, err := jsonfile.Read[struct {
		Envelope        string
		TransactionHash common.Hash
	}]("spec/testvectors/public-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	raw := common.FromHex(v.Envelope)
	id := receiver.host.ID()
	if err := sender.host.Connect(t.Context(), peer.AddrInfo{ID: id, Addrs: receiver.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.host.Call(t.Context(), id, p2p.SubmitTransaction, append(bytes.Clone(raw), 0)); err == nil {
		t.Fatal("accepted trailing bytes")
	}
	if _, err := sender.host.Call(t.Context(), id, p2p.SubmitTransaction, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.host.Call(t.Context(), id, p2p.SubmitTransaction, raw); err != nil {
		t.Fatalf("duplicate submit: %v", err)
	}
	for _, after := range []common.Hash{{}, v.TransactionHash} {
		req, _ := protocol.MarshalSSZ(&p2p.TxInventoryRequest{After: after, Limit: 1})
		body, err := sender.host.Call(t.Context(), id, p2p.TransactionInventory, req)
		var inv p2p.TxInventoryPage
		if err != nil || p2p.Decode(body, &inv) != nil {
			t.Fatal("inventory", err)
		}
		if after == v.TransactionHash {
			if len(inv.Items) != 0 {
				t.Fatal("cursor repeated transaction")
			}
		} else if len(inv.Items) != 1 || inv.Items[0] != (p2p.TxAnnouncement{Hash: v.TransactionHash, Size: uint32(len(raw))}) {
			t.Fatal("inventory differs")
		}
	}
	q := p2p.TxPullRequest{Hashes: []common.Hash{common.HexToHash("0x01"), v.TransactionHash}, Budget: uint32(len(raw))}
	req, _ := protocol.MarshalSSZ(&q)
	body, err := sender.host.Call(t.Context(), id, p2p.TransactionsByHash, req)
	var response p2p.TxResponse
	if err != nil || p2p.Decode(body, &response) != nil || len(response.Items) != 1 || !bytes.Equal(response.Items[0], raw) {
		t.Fatalf("partial pull differs: %v", err)
	}
	if _, err := response.Decode(q); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledHeaderAnnouncement(t *testing.T) {
	t.Chdir("../..")
	peersAtHeightOne := archivedServices(t, "consensus", "normal")
	local := peersAtHeightOne[0]
	fork := peersAtHeightOne[1]
	before := local.node.Head()
	h, err := local.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	send := func(h protocol.SignedHeader) pubsub.ValidationResult {
		raw, err := protocol.MarshalSSZ(&h)
		if err != nil {
			t.Fatal(err)
		}
		return local.headerExchange().ValidateGossip(t.Context(), fork.host.ID(), &pubsub.Message{Message: &pb.Message{Data: raw}, ValidatorData: time.Unix(int64(h.Header.Time), 0)})
	}
	if send(h) != pubsub.ValidationAccept {
		t.Fatal("installed header rejected")
	}
	other, err := fork.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	forged := other
	forged.Signature = h.Signature
	if send(forged) != pubsub.ValidationReject || len(local.node.RouteAuthority().Sequencers) == 0 {
		t.Fatal("unauthenticated header altered authority")
	}
	if send(other) != pubsub.ValidationIgnore || len(local.node.RouteAuthority().Sequencers) != 0 || local.node.Head() != before {
		t.Fatal("authenticated conflict did not halt at installed head")
	}
	if send(h) != pubsub.ValidationIgnore {
		t.Fatal("halted receiver penalized a valid header")
	}
}

func TestPublicGossipAdmission(t *testing.T) {
	t.Chdir("../..")
	s := archivedServices(t, "consensus")[0]
	pool, err := txpool.New(s.node.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	s.pool = pool
	v, err := jsonfile.Read[struct{ Envelope string }]("spec/testvectors/public-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	valid := common.FromHex(v.Envelope)
	submit := func(data []byte) pubsub.ValidationResult {
		return s.validateTransactionGossip(t.Context(), peer.ID("forwarder"), &pubsub.Message{Message: &pb.Message{Data: data}})
	}
	if got := submit(append(bytes.Clone(valid), 0)); got != pubsub.ValidationReject {
		t.Errorf("malformed envelope: got %v", got)
	}
	invalidSig := bytes.Clone(valid)
	copy(invalidSig[len(invalidSig)-32:], bytes.Repeat([]byte{0xff}, 32))
	if got := submit(invalidSig); got != pubsub.ValidationReject {
		t.Errorf("invalid signature: got %v", got)
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(valid); err != nil {
		t.Fatal(err)
	}
	unfunded, err := crypto.HexToECDSA("0000000000000000000000000000000000000000000000000000000000000042")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		chainID *big.Int
		want    pubsub.ValidationResult
	}{
		{"insufficient balance", tx.ChainId(), pubsub.ValidationIgnore},
		{"wrong network", new(big.Int).Add(tx.ChainId(), big.NewInt(1)), pubsub.ValidationReject},
	} {
		signed, err := types.SignNewTx(unfunded, types.LatestSignerForChainID(tc.chainID), &types.DynamicFeeTx{ChainID: tc.chainID, Gas: tx.Gas(), To: tx.To(), GasFeeCap: tx.GasFeeCap(), GasTipCap: tx.GasTipCap()})
		if err != nil {
			t.Fatal(err)
		}
		body, err := signed.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		if got := submit(body); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := submit(valid); got != pubsub.ValidationAccept {
		t.Fatalf("valid envelope: got %v", got)
	}
}

func TestInventoryBudgetCursor(t *testing.T) {
	t.Chdir("../..")
	peersAtHeightOne := archivedServices(t, "consensus", "consensus")
	local := peersAtHeightOne[0]
	pool, err := txpool.New(local.node.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	local.pool = pool
	remote := peersAtHeightOne[1]
	id := remote.host.ID()
	if err := local.host.Connect(t.Context(), peer.AddrInfo{ID: id, Addrs: remote.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	// The first entry can consume the entire byte budget. Its body is no longer
	// available. A short last page must still advance to the second entry.
	v, err := jsonfile.Read[struct {
		Envelope        string
		TransactionHash common.Hash
	}]("spec/testvectors/public-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	raw := common.FromHex(v.Envelope)
	first := common.HexToHash("0x1")
	remote.host.Handle(p2p.TransactionInventory, func(_ peer.ID, body []byte) ([]byte, error) {
		var q p2p.TxInventoryRequest
		if err := p2p.Decode(body, &q); err != nil {
			return nil, err
		}
		items := []p2p.TxAnnouncement{{Hash: v.TransactionHash, Size: uint32(len(raw))}}
		if q.After == (common.Hash{}) {
			items = append([]p2p.TxAnnouncement{{Hash: first, Size: p2p.TxLimit}}, items...)
		}
		return protocol.MarshalSSZ(&p2p.TxInventoryPage{Items: items})
	})
	remote.host.Handle(p2p.TransactionsByHash, func(_ peer.ID, body []byte) ([]byte, error) {
		var q p2p.TxPullRequest
		if err := p2p.Decode(body, &q); err != nil {
			return nil, err
		}
		var resp p2p.TxResponse
		if len(q.Hashes) == 1 && q.Hashes[0] == v.TransactionHash {
			resp.Items = [][]byte{raw}
		}
		return protocol.MarshalSSZ(&resp)
	})
	cursor := local.host.PullInventory(t.Context(), id, common.Hash{}, local.pullTransactions)
	if cursor != first {
		t.Fatalf("inventory cursor %x", cursor)
	}
	if next := local.host.PullInventory(t.Context(), id, cursor, local.pullTransactions); next != (common.Hash{}) || pool.PooledTransaction(v.TransactionHash) == nil {
		t.Fatal("second transaction never reached admission")
	}
}

func TestPublicInventorySources(t *testing.T) {
	t.Chdir("../..")
	peersAtHeightOne := archivedServices(t, "consensus", "consensus", "consensus")
	local := peersAtHeightOne[0]
	seed := peersAtHeightOne[1]
	seq := peersAtHeightOne[2]
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	accept := func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
		return pubsub.ValidationAccept
	}
	mesh, err := local.host.JoinPublic(ctx, nil, accept, accept, accept)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mesh.Routing.Close() }()
	local.mesh = mesh
	seq.host.Handle(p2p.TransactionInventory, func(peer.ID, []byte) ([]byte, error) { return nil, nil })
	seed.host.Handle(p2p.HeadersByRange, seed.headerExchange().ServeRange)
	remote := peer.AddrInfo{ID: seq.host.ID(), Addrs: seq.host.Addrs()}
	if err := local.host.Connect(ctx, remote); err != nil {
		t.Fatal(err)
	}
	if err := local.host.Peerstore().AddProtocols(remote.ID, p2p.TransactionInventory.ID()); err != nil {
		t.Fatal(err)
	}
	seeds := []peer.AddrInfo{{ID: seed.host.ID(), Addrs: seed.host.Addrs()}}
	local.archives = []peer.ID{seed.host.ID(), seq.host.ID()}
	configured := local.publicSources(ctx, seeds, "", time.Time{})
	if !slices.Equal(configured[:2], local.archives) {
		t.Fatalf("archive order %v", configured)
	}
	sources := local.publicSources(ctx, seeds, seq.host.ID(), time.Time{})
	if sources[0] != seq.host.ID() {
		t.Fatalf("lost progressing source %v", sources)
	}
	local.archives = nil
	if !slices.Contains(sources, seed.host.ID()) {
		t.Fatal("empty DHT hid configured seed")
	}
	sources = local.publicSources(ctx, seeds, "", time.Time{})
	if !slices.Contains(sources, seq.host.ID()) {
		t.Fatal("connected transaction source absent from inventory recovery")
	}
	awaitRemoteHead(t, local.host, seed.host.ID(), seed.commonHead())
	awaitRemoteHead(t, local.host, remote.ID, seq.commonHead())
	metrics, err := telemetry.New(ctx, telemetry.Config{}, "gateway", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	local.host.SetTelemetry(metrics)
	q := newSyncSchedule()
	history := local.historySources(sources)
	if slices.Contains(history, remote.ID) || !slices.Contains(history, seed.host.ID()) {
		t.Fatalf("history peers %v", history)
	}
	if r := local.syncSources(ctx, history, q); r.State != waitingHeader || r.Source != seed.host.ID() || q.retry() != nil {
		t.Fatalf("transaction-only peer affected history: %+v", r)
	}
	// A configured peer with incomplete Identify is still eligible for a
	// first request. Explicit refusal suppresses retry on that connection.
	if err := local.host.Peerstore().RemoveProtocols(remote.ID, p2p.TransactionInventory.ID()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(local.historySources(sources), remote.ID) {
		t.Fatal("lost unclassified source")
	}
	for range 2 {
		if r := local.syncSources(ctx, sources, q); r.State != waitingHeader || !q.attempts[remote.ID].noHeaders || q.retry() != nil {
			t.Fatalf("unsupported source %+v", r)
		}
	}
	// One range per distinct peer, no refresh on unsupported negotiation.
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var ranges uint64
	for _, f := range families {
		if f.GetName() != "metis_p2p_request_duration_seconds" {
			continue
		}
		for _, sample := range f.Metric {
			if sample.Label[0].GetValue() != "outbound" {
				continue
			}
			switch sample.Label[1].GetValue() {
			case "history/headers-by-range":
				ranges += sample.GetHistogram().GetSampleCount()
			case "status":
				t.Fatal("unsupported source triggered Status")
			}
		}
	}
	if ranges != 2 {
		t.Fatalf("range calls %d", ranges)
	}
	seq.host.Handle(p2p.HeadersByRange, seq.headerExchange().ServeRange)
	if err := local.host.Peerstore().AddProtocols(remote.ID, p2p.HeadersByRange.ID()); err != nil {
		t.Fatal(err)
	}
	if r := local.syncSources(ctx, []peer.ID{remote.ID}, q); r.State != waitingHeader || q.attempts[remote.ID].noHeaders {
		t.Fatalf("new capability ignored %+v", r)
	}
}

func TestActiveObjectsAtInstalledParent(t *testing.T) {
	t.Chdir("../..")
	peersAtHeightOne := archivedServices(t, "consensus", "consensus", "consensus")
	s := peersAtHeightOne[0]
	parent := s.node.Head()
	archive := unpackHistory(t, "consensus")
	raw, err := os.ReadFile(filepath.Join(archive, "2.ssz"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.node.PublicPlan(r.Open.PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	openDigest, err := protocol.SigningDigest(protocol.OpenSigning, &r.Open)
	if err != nil {
		t.Fatal(err)
	}
	a := protocol.PublicAuction{Open: r.Open, OpenSignature: alternateValidatorSignature(t, openDigest), Plan: plan}
	cache := func() p2p.AuctionRef {
		t.Helper()
		ref, err := p2p.AuctionReference(&a)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.cacheAuction(ref, &a); err != nil {
			t.Fatal(err)
		}
		return ref
	}
	open := cache()
	openDigest, err = protocol.SigningDigest(protocol.OpenSigning, &a.Open)
	if err != nil {
		t.Fatal(err)
	}
	a.OpenSignature = alternateValidatorSignature(t, openDigest)
	selDigest, err := protocol.SigningDigest(protocol.SelectionSigning, &r.Selection)
	if err != nil {
		t.Fatal(err)
	}
	a.Selection, a.SelectionSignature = r.Selection, alternateValidatorSignature(t, selDigest)
	a.Winner = &r.Winner
	selected := cache()
	// A late observer can receive the recovery snapshot as its first message.
	// All three original references must then work without another announcement.
	s.active = p2p.AuctionStore{}
	s.evidence = publicEvidence{}
	fixtureNotice, err := protocol.NewRecoveryNotice(r.Open, r.Selection, 1, r.Decision.DecisionWindowStart-protocol.NoticeLeadSeconds)
	if err != nil {
		t.Fatal(err)
	}
	noticeDigest, err := protocol.SigningDigest(protocol.NoticeSigning, &fixtureNotice)
	if err != nil {
		t.Fatal(err)
	}
	firstSig := alternateValidatorSignature(t, noticeDigest)
	a.Recovery = protocol.DeliveryRecovery{RecoveryRound: 1, Notice: &protocol.SignedRecoveryNotice{Notice: fixtureNotice, OriginalHeightValidatorSignature: firstSig}}
	notice := cache()
	firstRoot := s.active.Inventory(notice.Height).RecoveryRoot
	otherSig := alternateValidatorSignature(t, noticeDigest)
	a.Recovery.Notice.OriginalHeightValidatorSignature = otherSig[:]
	if cache() != notice || s.active.Inventory(notice.Height).RecoveryRoot != firstRoot {
		t.Fatal("alternate signature changed the cached notice identity")
	}
	otherStore := peersAtHeightOne[1]
	if err := otherStore.cacheAuction(notice, &a); err != nil || !otherStore.active.Contains(notice, firstRoot) {
		t.Fatal("independent caches disagree on authenticated notice identity", err)
	}
	original, err := protocol.MarshalSSZ(&a)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*protocol.PublicAuction)
	}{
		{"plan preimage", func(a *protocol.PublicAuction) { a.Plan[len(a.Plan)-1] ^= 1 }},
		{"parent plan", func(a *protocol.PublicAuction) { a.Plan[0] ^= 1 }},
		{"parent role", func(a *protocol.PublicAuction) { a.OpenSignature = a.Winner.Signature }},
		{"parent block", func(a *protocol.PublicAuction) { a.Open.Parent.BlockID[0] ^= 1 }},
		{"incomplete selection", func(a *protocol.PublicAuction) { a.Winner = nil }},
		{"bid descriptor", func(a *protocol.PublicAuction) { a.Winner.Descriptor.OriginalByteLength++ }},
		{"signed Notice", func(a *protocol.PublicAuction) { a.Recovery.Notice.Notice.WindowStart++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bad protocol.PublicAuction
			if err := p2p.Decode(original, &bad); err != nil {
				t.Fatal(err)
			}
			tc.change(&bad)
			if s.node.VerifyPublicAuction(&bad) == nil {
				t.Fatal("accepted altered signed material")
			}
		})
	}
	for _, ref := range []p2p.AuctionRef{notice, open, selected} {
		q, _ := protocol.MarshalSSZ(&ref)
		data, err := s.active.ServeObject("", q)
		if err != nil {
			t.Fatal(err)
		}
		var fetched protocol.PublicAuction
		if err = p2p.Decode(data, &fetched); err != nil {
			t.Fatal(err)
		}
		if err = s.node.VerifyPublicAuction(&fetched); err != nil {
			t.Fatal(err)
		}
		if ref == open {
			if fetched.Winner != nil {
				t.Fatal("Open snapshot disclosed a bid")
			}
		} else if fetched.Winner == nil || fetched.Winner.Bid != r.Winner.Bid || fetched.Winner.Descriptor != r.Winner.Descriptor || !bytes.Equal(fetched.Winner.Signature, r.Winner.Signature) {
			t.Fatal("selected snapshot did not recover the original signed winner")
		}
		if got, err := p2p.AuctionReference(&fetched); err != nil || got != ref {
			t.Fatalf("retrieved wrong auction stage %v for %v: %v", got, ref, err)
		}
	}
	// The active-object service cannot address a Reveal by its private descriptor.
	if _, err = s.active.ServeObject("", r.Winner.Descriptor.OriginalBytesHash[:]); err == nil {
		t.Fatal("private content address accepted")
	}
	privateQuery, _ := protocol.MarshalSSZ(&p2p.AuctionRef{Height: notice.Height, Auction: notice.Auction, Selection: common.Hash(r.Winner.Descriptor.OriginalBytesHash), Round: notice.Round})
	if _, err = s.active.ServeObject("", privateQuery); err == nil {
		t.Fatal("private content served for public reference")
	}
	if s.node.Head() != parent || s.evidence.Recovery != notice {
		t.Fatal("public objects modified head or round")
	}

	// A second complete Notice can have the same inventory reference. Its
	// original signed contents must be compared before treating it as a repeat.
	n := a.Recovery.Notice
	n.Notice.NoticeTime++
	n.Notice.WindowStart++
	n.Notice.RevealDeadline++
	if err := s.cacheAuction(notice, &a); err == nil || errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatalf("unauthenticated changed Notice: %v", err)
	}
	digest, err := n.Notice.SignDigest()
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	n.OriginalHeightValidatorSignature, err = testkeys.Sign(digest[:], key)
	if err != nil {
		t.Fatal(err)
	}
	other := peersAtHeightOne[2]
	if err := other.cacheAuction(notice, &a); err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int32
	other.host.Handle(p2p.AuctionInventory, s.active.ServeInventory)
	other.host.Handle(p2p.AuctionObject, func(id peer.ID, query []byte) ([]byte, error) {
		downloads.Add(1)
		return other.active.ServeObject(id, query)
	})
	id := other.host.ID()
	if err := s.host.Connect(t.Context(), peer.AddrInfo{ID: id, Addrs: other.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	auctionSubscriber{node: s}.refresh(t.Context(), id)
	if downloads.Load() != 0 {
		t.Fatal("downloaded already verified inventory")
	}
	other.host.Handle(p2p.AuctionInventory, other.active.ServeInventory)
	auctionSubscriber{node: s}.refresh(t.Context(), id)
	if err := s.node.VerifyPublicAuction(&a); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatalf("conflicting Notice under known inventory reference: %v", err)
	}
	// The other gateway has seen only its own Notice. Installing the archived
	// result must detect the conflict even without a competing announcement.
	if err := other.install(t.Context(), storage.SignedReplay{Record: raw}, nil); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatalf("final record conflicts with cached Notice: %v", err)
	}
	if other.node.Head() != parent || len(other.node.RouteAuthority().Sequencers) != 0 {
		t.Fatal("conflicting final record changed the parent or retained route authority")
	}
}

func validatorRotationRecords(t *testing.T) []hexutil.Bytes {
	t.Helper()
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
	records := make([]hexutil.Bytes, len(fixture.Steps))
	for i, step := range fixture.Steps {
		records[i] = step.Record
	}
	return records
}

func TestGatewayPullsValidatorRotation(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	records := validatorRotationRecords(t)
	source := serviceAtGenesis(t, "spec/genesis", "")
	for _, raw := range records[:2] {
		if err := source.node.Import(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	source.host.Update(source.node.RouteAuthority())
	source.handlers(ctx, true)
	source.host.Handle(p2p.HeadersByRange, source.headerExchange().ServeRange)
	for _, mode := range []string{"public", "dedicated"} {
		t.Run(mode, func(t *testing.T) {
			// B was stopped before the H2 rotation. Only A serves the missing record.
			dir := t.TempDir()
			stopped := serviceAtDataDir(t, dir, "spec/genesis", "")
			if err := stopped.node.Import(ctx, records[0]); err != nil {
				t.Fatal(err)
			}
			if err := stopped.node.Close(); err != nil {
				t.Fatal(err)
			}
			if err := stopped.host.Close(); err != nil {
				t.Fatal(err)
			}
			b := serviceAtDataDir(t, dir, "spec/genesis", "")
			old := b.node.RouteAuthority().Validator
			b.historyWake = make(chan struct{}, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			b.handlers(ctx, true)
			seed, err := peer.AddrInfoToP2pAddrs(&peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()})
			if err != nil {
				t.Fatal(err)
			}
			seeds := []string{seed[0].String()}
			if mode == "public" {
				pool, err := txpool.New(b.node.InstalledView, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = pool.Close() }()
				b.pool = pool
				if err := b.startExchange(ctx, Config{Listen: b.host.Addrs()[0].String(), Seeds: seeds}, true); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = b.mesh.Routing.Close() }()
			} else if err := b.startGatewayHistory(ctx, seeds); err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); b.workers.Wait() }()
			select {
			case <-b.historyWake:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.node.Head() != source.node.Head() || b.node.RouteAuthority().Validator == old {
				t.Fatal("gateway did not install the successor")
			}
			successor, err := crypto.ToECDSA(common.LeftPadBytes([]byte{6}, 32))
			if err != nil {
				t.Fatal(err)
			}
			signer, err := testkeys.Open(t.TempDir(), successor, l1source.Reference{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = signer.Close() }()
			route, err := source.node.RouteAuthority().Sign(ctx, signer, protocol.ValidatorRoute(), []byte(source.host.ID()), wallClock{}.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := b.verifyValidator(source.host.ID(), route); err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(records[0])
			if err != nil {
				t.Fatal(err)
			}
			if b.verifyValidator(source.host.ID(), historicalValidatorRoute(t, r.Open, source.host.ID())) == nil {
				t.Fatal("retired publisher admitted")
			}
		})
	}
}

func TestDelayedNoticeAfterValidatorRotation(t *testing.T) {
	t.Chdir("../..")
	records := validatorRotationRecords(t)
	record, err := protocol.DecodeRecord(records[1])
	if err != nil {
		t.Fatal(err)
	}
	packet := firstRecoveryPacket(t, record, record.Selection.RevealDeadline+1, nil)
	snapshot := packet.Record.PublicAuction(packet.Plan)
	ref, err := p2p.AuctionReference(&snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"direct selection", "gateway publication", "late Open", "late Selection"} {
		t.Run(path, func(t *testing.T) {
			s := serviceAtGenesis(t, "spec/genesis", "")
			for _, raw := range records[:2] {
				if err := s.node.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
			}
			id := s.host.ID()
			route := historicalValidatorRoute(t, record.Open, id)
			if err := s.verifyValidator(id, route); err == nil {
				t.Fatal("retired Validator still authorized at the current height")
			}
			packet := packet
			switch path {
			case "late Open":
				packet.Record.Open.Attempt++
				digest, err := protocol.SigningDigest(protocol.OpenSigning, &packet.Record.Open)
				if err != nil {
					t.Fatal(err)
				}
				packet.Record.OpenSignature = alternateValidatorSignature(t, digest)
			case "late Selection":
				packet.Record.Recovery = protocol.DeliveryRecovery{}
				packet.Record.Selection.SignedTime++
				packet.Record.Selection.RevealDeadline++
				digest, err := protocol.SigningDigest(protocol.SelectionSigning, &packet.Record.Selection)
				if err != nil {
					t.Fatal(err)
				}
				packet.Record.SelectionSignature = alternateValidatorSignature(t, digest)
			}
			receive := func(from peer.ID) error {
				if path == "late Open" {
					_, err := s.receiveOpen(t.Context(), from, route, &protocol.SignedOpen{Open: packet.Record.Open, Signature: packet.Record.OpenSignature})
					return err
				}
				if path == "direct selection" || path == "late Selection" {
					_, err := s.receiveSelection(t.Context(), from, route, &packet)
					return err
				}
				return s.acceptPublication(from, &p2p.AuctionEnvelope{Route: route, Auction: snapshot}, ref)
			}
			if err := receive(peer.ID("wrong-peer")); err == nil || s.node.Halted() {
				t.Fatal("historical route accepted a different peer", err)
			}
			head := s.node.Head()
			if err := receive(id); !errors.Is(err, consensus.ErrSafetyHalt) || s.node.Head() != head {
				t.Fatal("retired Validator's late signed conflict failed to halt", err)
			}
		})
	}
}

func TestDelayedOpenGossipAfterResult(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	relay, installed := nodes[0], nodes[1]
	if err := installed.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	head := installed.node.Head()
	raw, err := installed.node.Records().InstalledRecord(head.H)
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The relay is still at H1. It only knows a signed retry of the auction
	// for which the receiver has already installed a selected Result.
	plan, err := relay.node.PublicPlan(r.Open.PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	r.Open.Attempt++
	digest, err := protocol.SigningDigest(protocol.OpenSigning, &r.Open)
	if err != nil {
		t.Fatal(err)
	}
	retry := protocol.PublicAuction{Open: r.Open, OpenSignature: alternateValidatorSignature(t, digest), Plan: plan}
	ref, err := p2p.AuctionReference(&retry)
	if err != nil {
		t.Fatal(err)
	}
	if err := relay.cacheAuction(ref, &retry); err != nil {
		t.Fatal(err)
	}
	relay.active.Serve(relay.host)
	id := relay.host.ID()
	if err := installed.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: relay.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	announced, err := protocol.MarshalSSZ(&ref)
	if err != nil {
		t.Fatal(err)
	}
	msg := &pubsub.Message{Message: &pb.Message{Data: announced}}
	got := (auctionSubscriber{node: installed}).validate(ctx, id, msg)
	if got != pubsub.ValidationIgnore || !installed.node.Halted() || installed.node.Head() != head || installed.active.Read(ref) != nil {
		t.Fatalf("late retry must halt without relaying or reinstalling: %v", got)
	}
}

func TestDelayedNoticeGossipAfterResult(t *testing.T) {
	t.Chdir("../..")
	nodes := archivedServices(t, "consensus", "consensus")
	gateway, downstream := nodes[0], nodes[1]
	raw, err := os.ReadFile(filepath.Join(unpackHistory(t, "consensus"), "2.ssz"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := gateway.node.PublicPlan(r.Open.PublicationPlan)
	if err != nil {
		t.Fatal(err)
	}
	packet := firstRecoveryPacket(t, r, r.Decision.DecisionWindowStart-protocol.NoticeLeadSeconds, plan)
	auction := packet.Record.PublicAuction(packet.Plan)
	ref, err := p2p.AuctionReference(&auction)
	if err != nil {
		t.Fatal(err)
	}
	announced, err := protocol.MarshalSSZ(&ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range nodes {
		if err := s.install(t.Context(), storage.SignedReplay{Record: raw}, nil); err != nil {
			t.Fatal(err)
		}
		s.active.Serve(s.host)
	}
	sender := peer.ID("original-validator")
	envelope := p2p.AuctionEnvelope{Auction: auction, Route: historicalValidatorRoute(t, r.Open, sender)}
	if err := gateway.acceptPublication(sender, &envelope, ref); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	id := gateway.host.ID()
	if err := downstream.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: gateway.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	msg := &pubsub.Message{Message: &pb.Message{Data: announced}}
	if got := (auctionSubscriber{node: downstream}).validate(ctx, id, msg); got != pubsub.ValidationAccept {
		t.Fatalf("peer could not validate the gateway's delayed Notice reference: %v", got)
	}
	fetched, err := gateway.host.FetchAuction(ctx, downstream.host.ID(), ref)
	if err != nil || fetched.Recovery.Notice == nil || fetched.Recovery.Notice.Notice != auction.Recovery.Notice.Notice {
		t.Fatalf("forwarding peer could not serve the signed Notice: %v", err)
	}
	for _, s := range nodes {
		if s.node.Head().H != ref.Height || s.node.Halted() || len(s.active.Inventory(ref.Height).Refs) != 0 {
			t.Fatal("delayed Notice altered the installed head or reopened active inventory")
		}
	}
}

func TestRangeCatchUpDoesNotTriggerInventoryFanout(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", HistoryFull)
	waitForPathHistory(t, local)
	local.headerWake = make(chan struct{}, 1)
	remote := archivedServices(t, "consensus")[0]
	remote.host.Handle(p2p.HeadersByRange, remote.headerExchange().ServeRange)
	var tx, auctions atomic.Int32
	remote.host.Handle(p2p.TransactionInventory, func(peer.ID, []byte) ([]byte, error) {
		tx.Add(1)
		return protocol.MarshalSSZ(&p2p.TxInventoryPage{})
	})
	remote.host.Handle(p2p.AuctionInventory, func(peer.ID, []byte) ([]byte, error) {
		auctions.Add(1)
		return protocol.MarshalSSZ(&p2p.ActiveAuctionInventory{})
	})
	id := remote.host.ID()
	if err := local.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: remote.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	ids := []peer.ID{id}
	q := newSyncSchedule()
	if r := local.syncSources(ctx, ids, q); r.State != syncingHistory || local.commonHead() != remote.commonHead() || len(local.headerWake) != 1 {
		t.Fatal("missing range wake", r)
	}
	tick := make(chan time.Time, 1)
	check := func(want int32) {
		t.Helper()
		event, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if local.waitDiscovery(event, tick, nil, nil) {
			local.refreshInventories(ctx, ids, map[peer.ID]common.Hash{}, auctionSubscriber{node: local})
		}
		if event.Err() != nil || tx.Load() != want || auctions.Load() != want {
			t.Fatalf("tx=%d auctions=%d want=%d event=%v", tx.Load(), auctions.Load(), want, event.Err())
		}
	}
	check(0)
	tick <- time.Now()
	check(1)
	local.inventoryWake = make(chan struct{}, 1)
	raw, err := protocol.MarshalSSZ(&p2p.AuctionRef{Height: local.commonHead().H + 2})
	if err != nil {
		t.Fatal(err)
	}
	subscriber := auctionSubscriber{node: local}
	if subscriber.validate(ctx, id, &pubsub.Message{Message: &pb.Message{Data: raw}}) != pubsub.ValidationIgnore {
		t.Fatal("accepted future auction")
	}
	check(2)
}

func TestPublicSecondaryCommitmentAfterPage(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	local, source := nodes[0], nodes[1]
	id := source.host.ID()
	var pages atomic.Int32
	serve := source.headerExchange().ServeRange
	source.host.Handle(p2p.HeadersByRange, func(id peer.ID, raw []byte) ([]byte, error) {
		pages.Add(1)
		return serve(id, raw)
	})
	if err := local.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: source.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	q := newSyncSchedule()
	if got := local.syncFrom(ctx, id, q); got.State != waitingHeader || pages.Load() != 1 {
		t.Fatal("initial page", got)
	}
	primary := q.attempts[id].target.connection
	claim := source.node.RouteAuthority()
	claim.Head.ExecutionRoot[0] ^= 1
	other := additionalProgressHost(t, local, source, claim)
	other.SetStreamHandler("/metis/status/1.0.0", func(st network.Stream) { _ = st.Reset() })
	if got := local.syncFrom(ctx, id, q); got.State != waitingHeader {
		t.Fatal(got)
	}
	timeout := time.After(3 * time.Second)
	for len(local.host.ProgressPaths(id)) != 1 {
		select {
		case <-local.host.Progress():
		case <-timeout:
			t.Fatal("unchecked secondary commitment")
		}
	}
	if _, conn := local.host.CachedProgress(id); conn != primary || pages.Load() != 1 || local.node.Halted() {
		t.Fatal("healthy path or cached page lost")
	}
}

func TestPublicReplacementDuringBackoff(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	local, source := nodes[0], nodes[1]
	id := source.host.ID()
	var calls atomic.Int32
	source.host.Handle(p2p.HeadersByRange, func(peer.ID, []byte) ([]byte, error) {
		calls.Add(1)
		return nil, errors.New("range unavailable")
	})
	if err := local.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: source.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	q := newSyncSchedule()
	q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
	if got := local.syncFrom(ctx, id, q); got.State != blockedHistory || calls.Load() != 1 {
		t.Fatal("missing initial failure", got)
	}
	a := q.attempts[id]
	replacement := additionalProgressHost(t, local, source, source.node.RouteAuthority())
	replacement.Handle(p2p.HeadersByRange, func(id peer.ID, raw []byte) ([]byte, error) {
		calls.Add(1)
		return source.headerExchange().ServeRange(id, raw)
	})
	if got := local.syncFrom(ctx, id, q); got.State != blockedHistory || calls.Load() != 1 || q.attempts[id].next != a.next {
		t.Fatal("coexisting path disturbed backoff", got)
	}
	for _, c := range local.host.Network().ConnsToPeer(id) {
		if c.ID() == a.target.connection {
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(local.host.ProgressPaths(id)) != 1 || !time.Now().Before(a.next) {
		t.Fatal("expected replacement before retry deadline")
	}
	if got := local.syncFrom(ctx, id, q); got.State != waitingHeader || calls.Load() != 2 || q.retry() != nil {
		t.Fatalf("replacement requests=%d result=%v", calls.Load()-1, got)
	}
}

func TestPublicPreferredPathMismatchDuringBackoff(t *testing.T) {
	t.Run("switch connection", func(t *testing.T) { preferredMismatch(t, mismatchScenario{public: true, switchPath: true}) })
	t.Run("same connection", func(t *testing.T) { preferredMismatch(t, mismatchScenario{public: true}) })
}

func TestCorePreferredPathMismatchDuringBackoff(t *testing.T) {
	preferredMismatch(t, mismatchScenario{switchPath: true})
}

type mismatchScenario struct {
	public, switchPath bool
}

func preferredMismatch(t *testing.T, scenario mismatchScenario) {
	t.Helper()
	t.Chdir("../..")
	ctx := t.Context()
	local := archivedServices(t, "consensus")[0]
	source := serviceAtGenesis(t, "spec/genesis", "")
	id := source.host.ID()
	low := source.node.RouteAuthority()
	high := low
	if scenario.switchPath {
		high = local.node.RouteAuthority()
		high.Head.H++
		source.host.Update(high)
	}
	if err := local.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: source.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, id, high.Head)
	other := source.host
	hosts := []*p2p.Host{source.host}
	if scenario.switchPath {
		other = additionalProgressHost(t, local, source, low)
		hosts = append(hosts, other)
	}
	method := p2p.HeadersByRange
	if !scenario.public {
		method = p2p.SignedReplayManifest
	}
	syncFailed := func(q *syncSchedule) bool {
		if scenario.public {
			return local.syncFrom(ctx, id, q).State == blockedHistory
		}
		return local.scheduledSync(ctx, peer.AddrInfo{ID: id}, false, q) != nil
	}
	var pages atomic.Int32
	for _, h := range hosts {
		h.Handle(method, func(peer.ID, []byte) ([]byte, error) {
			pages.Add(1)
			return nil, errors.New("range unavailable")
		})
	}
	q := newSyncSchedule()
	q.sample = func(time.Duration) time.Duration { return syncRetryMaxInterval }
	if !syncFailed(q) || pages.Load() != 1 {
		t.Fatal("missing initial failure")
	}
	a := q.attempts[id]
	if scenario.switchPath {
		for _, c := range local.host.Network().ConnsToPeer(id) {
			if c.ID() == a.target.connection {
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
		awaitRemoteHead(t, local.host, id, low.Head)
	}
	refresh := watchStatusRefresh(other)
	claim := local.node.RouteAuthority()
	claim.Head.ExecutionRoot[0] ^= 1
	other.Update(claim)
	awaitRemoteHead(t, local.host, id, claim.Head)
	if !syncFailed(q) || q.attempts[id].next != a.next || pages.Load() != 1 {
		t.Fatal("preferred path change disturbed range retry")
	}
	select {
	case <-refresh:
	case <-time.After(time.Until(a.next)):
		t.Fatal("new preferred commitment received no Status check before range retry")
	}
	if local.node.Halted() || local.commonHead().H != 1 {
		t.Fatal("unverified claim changed installed state")
	}
}

func TestHistoricalComparisonCache(t *testing.T) {
	var a syncAttempt
	installed := protocol.Head{H: 2}
	history := protocol.Head{H: 1}
	path := p2p.ProgressPath{Connection: "secondary", Head: history}
	reads := 0
	lookup := func(h uint64) (protocol.Head, error) {
		reads++
		if h != history.H {
			t.Fatalf("unexpected lookup H%d", h)
		}
		if reads == 1 {
			return protocol.Head{}, errors.New("temporarily unavailable")
		}
		return history, nil
	}
	check := func(wantReads int, want ...p2p.ProgressPath) {
		t.Helper()
		got := a.comparePaths([]p2p.ProgressPath{path}, installed, lookup)
		if reads != wantReads || !slices.Equal(got, want) {
			t.Fatalf("reads=%d mismatches=%v, want %d and %v", reads, got, wantReads, want)
		}
	}
	check(1)
	check(2)
	installed.H++
	check(2)
	path.Head.ExecutionRoot[0] ^= 1
	path.Revision++
	check(3, path)
	check(3)
	path.Revision++
	check(4, path)
	path.Connection = "replacement"
	check(5, path)
}
