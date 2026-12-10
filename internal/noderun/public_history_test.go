package noderun

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	metisnode "github.com/metisl2/metis/node"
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
				return local.headerExchange().ValidateGossip(t.Context(), b.host.ID(), &pubsub.Message{Message: &pb.Message{Data: raw}})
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
				if send(second) != pubsub.ValidationReject {
					t.Fatal("second signed result accepted")
				}
			} else if err := local.install(t.Context(), bundle, nil); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatalf("import returned %v", err)
			}
			restart()
			// A persisted halt predates any source contacted after restarting.
			local.syncSources(t.Context(), []peer.ID{a.host.ID()})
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
