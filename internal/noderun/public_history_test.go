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

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

func TestUninstalledHeaderConflict(t *testing.T) {
	t.Chdir("../..")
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
	t.Run("unsupported protocol preserves peer and local head", func(t *testing.T) {
		local := serviceAtGenesis(t, "spec/genesis", "")
		at := second.Header.ExecutionTime
		schedule, err := protocol.NewSchedule(1, local.image.Execution.Timestamp, []protocol.ProtocolUpgrade{{Timestamp: at, Version: 2}})
		if err != nil {
			t.Fatal(err)
		}
		local.image.Schedule = schedule
		// This client knows the activation, but cannot authenticate V2 yet.
		received := time.Unix(int64(second.Header.Time), 0)
		if result := local.acceptGossipHeader(second, received); result != pubsub.ValidationIgnore {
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
			local := serviceAtDataDir(t, dir, "spec/genesis", "")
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
			if err := local.install(t.Context(), bundle, nil); err != nil {
				t.Fatal(err)
			}
			if err := local.node.Close(); err != nil {
				t.Fatal(err)
			}
			restarted := serviceAtDataDir(t, dir, "spec/genesis", "")
			message.ValidatorData = time.Unix(int64(second.Header.Time), 0)
			if got := restarted.headerExchange().ValidateGossip(t.Context(), b.host.ID(), message); got != pubsub.ValidationIgnore || restarted.evidence.HeaderTiming != tc.reason || !restarted.evidence.HeaderReceived.Equal(tc.receipt) || restarted.node.Head().H != 1 {
				t.Fatal("retransmission changed original PBTS observation", got)
			}
		})
	}
	t.Run("authenticated gossip keeps its early receipt", func(t *testing.T) {
		local := serviceAtDataDir(t, t.TempDir(), "spec/genesis", "")
		local.headers = make(chan protocol.SignedHeader, 1)
		direct := time.Unix(int64(second.Header.Time), 123)
		early := direct.Add(-2 * time.Second)
		if got := local.acceptGossipHeader(second, early); got != pubsub.ValidationIgnore {
			t.Fatal(got)
		}
		if err := local.installReceived(t.Context(), bundle, nil, p2p.PublicationArrival{Received: direct}); err != nil || local.node.Head().H != 1 ||
			!local.evidence.HeaderReceived.Equal(early) || local.evidence.HeaderTiming != consensus.ErrReceiptTime.Error() || len(local.headers) != 0 {
			t.Fatalf("direct publication replaced the earlier overflow receipt: %+v, %v", local.evidence, err)
		}
	})
	t.Run("invalid gossip before a timely direct publication", func(t *testing.T) {
		local := serviceAtDataDir(t, t.TempDir(), "spec/genesis", "")
		local.headers = make(chan protocol.SignedHeader, 1)
		received := time.Unix(int64(second.Header.Time), 123)
		invalid := second
		invalid.Signature = first.Signature
		if got := local.acceptGossipHeader(invalid, received); got != pubsub.ValidationReject {
			t.Fatal("invalid overflow was not rejected", got)
		}
		if err := local.installReceived(t.Context(), bundle, nil, p2p.PublicationArrival{Received: received}); err != nil || !local.evidence.HeaderReceived.Equal(received) {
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
		local := serviceAtDataDir(t, t.TempDir(), "spec/genesis", "")
		local.headers = make(chan protocol.SignedHeader, 1)
		if err := local.install(t.Context(), bundle, nil); err != nil || len(local.headers) != 0 {
			t.Fatal("historical replay originated gossip", err)
		}
		received := time.Unix(int64(second.Header.Time), 123)
		if err := local.installReceived(t.Context(), bundle, nil, p2p.PublicationArrival{Received: received}); err != nil || len(local.headers) != 1 || !local.evidence.HeaderReceived.Equal(received) {
			t.Fatal("timely publication did not announce installed head", err)
		}
	})
	for _, path := range []string{"gossip", "import"} {
		t.Run(path, func(t *testing.T) {
			dir := t.TempDir()
			n, img, err := openNode(dir, "spec/genesis")
			if err != nil {
				t.Fatal(err)
			}
			local := &service{node: n, mu: n.Coordinator(), host: a.host}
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
			} else if err := local.install(t.Context(), bundle, nil); !errors.Is(err, consensus.ErrSafetyHalt) {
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
