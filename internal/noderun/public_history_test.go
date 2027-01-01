package noderun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

func TestUninstalledHeaderConflict(t *testing.T) {
	t.Parallel()
	peersAtHeightOne := archivedServices(t, "normal", "consensus")
	a := peersAtHeightOne[0]
	b := peersAtHeightOne[1]
	first, err := a.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := b.node.ExportSignedReplay(1)
	if err != nil {
		t.Fatal(err)
	}
	anchor := a.image.Anchor()
	validator, err := testkeys.Open(t.TempDir(), auctionFixtureKey(t, 1).Private, l1source.ArchivedFacts{anchor.Finality: anchor})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = validator.Close() }()
	for _, scenario := range []string{"advance_and_halt", "overlap", "halt_only", "invalid"} {
		t.Run(scenario, func(t *testing.T) {
			local := serviceAtGenesis(t, testGenesis, "")
			local.historyWake = make(chan struct{}, 1)
			local.signatureWake = make(chan struct{}, 1)
			switch scenario {
			case "advance_and_halt":
				wrong := b.node.Head().BlockAnchor()
				wrong.BlockID[0] ^= 1
				id := common.Hash{42}
				if err := local.node.PublishSettlement(protocol.SettlementFacts{Network: local.image.NetworkInstanceID(), Genesis: local.image.Commitments.GenesisBlockID, Instance: common.Hash{1}, DATracking: true, Finalized: &wrong, FinalizedID: id, FinalizedRecords: []protocol.FinalizedRange{{Head: wrong, ID: id}}}); err != nil {
					t.Fatal(err)
				}
			case "overlap":
				if err := local.node.Import(t.Context(), bundle.Record); err != nil {
					t.Fatal(err)
				}
			}
			route, err := local.node.RouteAuthority().Sign(t.Context(), validator, protocol.ValidatorRoute(), []byte(a.host.ID()), wallClock{}.Now())
			if err != nil {
				t.Fatal(err)
			}
			gateway := peer.AddrInfo{ID: local.host.ID(), Addrs: local.host.Addrs()}
			if err := (p2p.Reservations{}).Ensure(t.Context(), a.host, gateway, route); err != nil || !local.host.AllowReserve(a.host.ID(), nil) {
				t.Fatal("validator route unavailable before installation", err)
			}
			record, err := protocol.DecodeRecord(bundle.Record)
			if err != nil {
				t.Fatal(err)
			}
			auction := protocol.PublicAuction{Open: record.Open}
			ref, err := p2p.AuctionReference(&auction)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = local.active.PutVerified(ref, &auction); err != nil {
				t.Fatal(err)
			}
			if scenario == "halt_only" {
				if err := local.node.ObserveNextHeader(second, nil); err != nil {
					t.Fatal(err)
				}
			}
			var result installResult
			err = local.withWriter(func(w chainWriter) error {
				var e error
				result, e = w.apply(func() error {
					switch scenario {
					case "invalid":
						return local.node.Import(t.Context(), bundle.Record[:1])
					case "halt_only":
						return local.node.ObserveNextHeader(first, nil)
					}
					return local.node.Import(t.Context(), bundle.Record)
				})
				return e
			})
			advance, halt := scenario == "advance_and_halt", scenario == "advance_and_halt" || scenario == "halt_only"
			if result.advanced() != advance || result.Halted != halt || errors.Is(err, consensus.ErrSafetyHalt) != halt || (err == nil) != (scenario == "overlap") || result.After != local.node.History().Head() {
				t.Fatalf("published result %+v, err %v", result, err)
			}
			if local.host.AllowReserve(a.host.ID(), nil) == halt {
				t.Fatalf("validator reservation after installation, expected halted=%v", halt)
			}
			if (len(local.historyWake) == 1) != advance || (len(local.signatureWake) == 1) != advance || (local.active.Read(ref) != nil) != (scenario == "halt_only" || scenario == "invalid") {
				t.Fatal("maintenance or auction disagrees with published progress")
			}
		})
	}
	t.Run("unsupported protocol preserves peer and local head", func(t *testing.T) {
		local := serviceAtGenesis(t, testGenesis, "")
		at := second.Header.ExecutionTime
		schedule, err := protocol.NewSchedule(1, local.image.Execution.Timestamp, []protocol.ProtocolUpgrade{{Timestamp: at, Version: 2}})
		if err != nil {
			t.Fatal(err)
		}
		local.image.Schedule = schedule
		// This client knows the activation, but cannot authenticate V2 yet.
		received := time.Unix(int64(second.Header.Time), 0)
		if result := local.acceptGossipHeader(t.Context(), second, received); result != pubsub.ValidationIgnore {
			t.Fatalf("scored an unsupported header as invalid: %v", result)
		}
		err = local.observeNextHeader(second, nil)
		if err == nil || syncFailure(err, true) == "invalid_header" || !strings.Contains(err.Error(), fmt.Sprintf("version 2 active at %d", at)) {
			t.Fatalf("missing upgrade information on sync: %v", err)
		}
		if local.node.ObservedHeight() != 0 || local.node.Halted() || local.evidence.Headers != 0 {
			t.Fatal("unsupported header changed the installed or observed head")
		}
	})
	for _, tc := range []struct {
		name    string
		receipt time.Time
		reason  string
	}{
		{"late", time.Unix(int64(second.Header.Time)+4, 123), consensus.ErrReceiptTime.Error()},
		{"unavailable", time.Time{}, "first receipt unavailable"},
	} {
		t.Run(tc.name+" gossip receipt survives replay and restart", func(t *testing.T) {
			dir := t.TempDir()
			local := serviceAtDataDir(t, dir, testGenesis, "")
			local.headerWake = make(chan struct{}, 1)
			raw, err := protocol.MarshalSSZ(&second)
			if err != nil {
				t.Fatal(err)
			}
			message := &pubsub.Message{Message: &pb.Message{Data: raw}, ValidatorData: tc.receipt}
			if got := local.headerExchange().ValidateGossip(t.Context(), b.host.ID(), message); got != pubsub.ValidationIgnore || local.evidence.HeaderHeight != 1 || local.evidence.HeaderParent != second.Header.ParentID || local.evidence.HeaderTiming != tc.reason || local.node.Head().H != 0 {
				t.Fatal("late header entered live path", got)
			}
			select {
			case <-local.headerWake:
			default:
				t.Fatal("late header did not wake history sync")
			}
			if err := replayFixture(t.Context(), local, bundle, p2p.PublicationArrival{}); err != nil {
				t.Fatal(err)
			}
			if err := local.node.Close(); err != nil {
				t.Fatal(err)
			}
			restarted := serviceAtDataDir(t, dir, testGenesis, "")
			message.ValidatorData = time.Unix(int64(second.Header.Time), 0)
			if got := restarted.headerExchange().ValidateGossip(t.Context(), b.host.ID(), message); got != pubsub.ValidationIgnore || restarted.evidence.HeaderTiming != tc.reason || !restarted.evidence.HeaderReceived.Equal(tc.receipt) || restarted.node.Head().H != 1 {
				t.Fatal("retransmission changed original PBTS observation", got)
			}
		})
	}
	t.Run("authenticated gossip keeps its early receipt", func(t *testing.T) {
		local := serviceAtDataDir(t, t.TempDir(), testGenesis, "")
		local.headers = make(chan protocol.SignedHeader, 1)
		direct := time.Unix(int64(second.Header.Time), 123)
		early := direct.Add(-2 * time.Second)
		if got := local.acceptGossipHeader(t.Context(), second, early); got != pubsub.ValidationIgnore {
			t.Fatal(got)
		}
		if err := replayFixture(t.Context(), local, bundle, p2p.PublicationArrival{Received: direct}); err != nil || local.node.Head().H != 1 ||
			!local.evidence.HeaderReceived.Equal(early) || local.evidence.HeaderTiming != consensus.ErrReceiptTime.Error() || len(local.headers) != 0 {
			t.Fatalf("direct publication replaced the earlier overflow receipt: %+v, %v", local.evidence, err)
		}
	})
	t.Run("invalid gossip before a timely direct publication", func(t *testing.T) {
		local := serviceAtDataDir(t, t.TempDir(), testGenesis, "")
		local.headers = make(chan protocol.SignedHeader, 1)
		received := time.Unix(int64(second.Header.Time), 123)
		invalid := second
		invalid.Signature = first.Signature
		if got := local.acceptGossipHeader(t.Context(), invalid, received); got != pubsub.ValidationReject {
			t.Fatal("invalid overflow was not rejected", got)
		}
		if err := replayFixture(t.Context(), local, bundle, p2p.PublicationArrival{Received: received}); err != nil || !local.evidence.HeaderReceived.Equal(received) {
			t.Fatal("direct receipt after invalid gossip", local.evidence, err)
		}
		select {
		case h := <-local.headers:
			if h.Header != second.Header || !bytes.Equal(h.Signature, second.Signature) {
				t.Fatal("announced different header")
			}
		default:
			t.Fatal("direct publication was not forwarded")
		}
	})
	t.Run("live publication after historical installation", func(t *testing.T) {
		local := serviceAtDataDir(t, t.TempDir(), testGenesis, "")
		local.headers = make(chan protocol.SignedHeader, 1)
		if err := replayFixture(t.Context(), local, bundle, p2p.PublicationArrival{}); err != nil || len(local.headers) != 0 {
			t.Fatal("historical replay originated gossip", err)
		}
		received := time.Unix(int64(second.Header.Time), 123)
		if err := replayFixture(t.Context(), local, bundle, p2p.PublicationArrival{Received: received}); err != nil || len(local.headers) != 1 || !local.evidence.HeaderReceived.Equal(received) {
			t.Fatal("timely publication did not announce installed head", err)
		}
	})
	for _, path := range []string{"gossip", "import"} {
		t.Run(path, func(t *testing.T) {
			dir := t.TempDir()
			nChain, img, err := openNode(dir, testGenesis)
			if err != nil {
				t.Fatal(err)
			}
			local := &service{liveChain: nChain, host: a.host}
			defer func() { _ = local.node.Close() }()
			send := func(h protocol.SignedHeader) pubsub.ValidationResult {
				raw, err := protocol.MarshalSSZ(&h)
				if err != nil {
					t.Fatal(err)
				}
				return local.headerExchange().ValidateGossip(t.Context(), b.host.ID(), &pubsub.Message{Message: &pb.Message{Data: raw}, ValidatorData: time.Unix(int64(h.Header.Time), 0)})
			}
			forged := second
			forged.Signature = first.Signature
			if send(forged) != pubsub.ValidationReject || send(first) != pubsub.ValidationAccept {
				t.Fatal("unauthenticated header blocked a valid announcement")
			}
			restart := func() {
				if err := local.node.Close(); err != nil {
					t.Fatal(err)
				}
				next, err := metisnode.OpenNode(dir, img)
				if err != nil {
					t.Fatal(err)
				}
				local.node = next
			}
			restart()
			if path == "gossip" {
				if send(second) != pubsub.ValidationIgnore {
					t.Fatal("second signed result accepted")
				}
			} else if err := replayFixture(t.Context(), local, bundle, p2p.PublicationArrival{}); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatalf("import returned %v", err)
			}
			restart()
			// A persisted halt predates any source contacted after restarting.
			local.syncSources(t.Context(), []peer.ID{a.host.ID()}, newSyncSchedule())
			w := httptest.NewRecorder()
			local.nodeStatus(w, nil)
			var status struct {
				State  string
				Source string
				Head   protocol.Head
			}
			if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || status.State != safetyHalt || status.Source != "" || status.Head != local.node.Head() {
				t.Fatalf("restart status %s: %v", w.Body, err)
			}
			if local.node.Head().H != 0 || !errors.Is(local.node.Import(t.Context(), bundle.Record), consensus.ErrSafetyHalt) {
				t.Fatal("lost safety halt at genesis")
			}
		})
	}
}
