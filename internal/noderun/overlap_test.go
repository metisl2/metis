package noderun

import (
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

func TestOvertakenHeadCommitment(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	local := serviceAtGenesis(t, "spec/genesis", HistoryFull)
	waitForPathHistory(t, local)
	source := archivedServices(t, "consensus")[0]
	claim := source.node.RouteAuthority()
	correct := claim.Head
	claim.Head.ExecutionRoot[0] ^= 1
	source.host.Update(claim)
	if err := source.node.ReplayDirectory(ctx, unpackHistory(t, "consensus"), 2, nil); err != nil {
		t.Fatal(err)
	}
	source.host.Handle(p2p.HeadersByRange, source.headerExchange().ServeRange)
	info := peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()}
	if err := local.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, info.ID, claim.Head)
	refresh := watchStatusRefresh(source.host)
	q := newSyncSchedule()
	result := local.syncFrom(ctx, info.ID, q)
	if local.commonHead() != source.commonHead() || local.node.Halted() {
		t.Fatalf("verified H2 missing: %v", result)
	}
	if result.State != syncingHistory {
		t.Errorf("valid page lost progress: %v", result)
	}
	if err := local.syncTarget(ctx, info, correct, nil); err != nil {
		t.Error("matching H1 rejected", err)
	}
	if err := local.syncTarget(ctx, info, claim.Head, nil); !errors.Is(err, p2p.ErrHeadMismatch) {
		t.Errorf("inconsistent H1: %v", err)
	}
	select {
	case <-refresh:
	case <-time.After(3 * time.Second):
		t.Fatal("Public missed H1 mismatch after installing H2")
	}
}

func TestHistoricalBlockIDConfirmation(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "consensus")
	local, source := nodes[0], nodes[1]
	if err := local.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	parent := local.commonHead()
	claim := source.node.RouteAuthority()
	claim.Head.BlockID[0] ^= 1
	source.host.Update(claim)
	info := peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()}
	if err := local.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, info.ID, claim.Head)
	refresh := watchStatusRefresh(source.host)
	err := local.scheduledSync(ctx, info, false, newSyncSchedule())
	if !errors.Is(err, p2p.ErrHeadMismatch) || local.commonHead() != parent || local.node.Halted() {
		t.Errorf("unsigned H1 mismatch after replay: %v", err)
	}
	select {
	case <-refresh:
	case <-time.After(3 * time.Second):
		t.Fatal("no confirmation for inconsistent historical BlockID")
	}
}

func watchStatusRefresh(host *p2p.Host) <-chan struct{} {
	refresh := make(chan struct{}, 1)
	host.SetStreamHandler("/metis/status/1.0.0", func(st network.Stream) {
		select {
		case refresh <- struct{}{}:
		default:
		}
		_ = st.Reset()
	})
	return refresh
}

// Both archives contain a signed H1 from the same Genesis. Check the
// signature before deciding what an inconsistent page tip means.
func TestSignedPageOverlap(t *testing.T) {
	t.Chdir("../..")
	ctx := t.Context()
	nodes := archivedServices(t, "consensus", "normal")
	local, source := nodes[0], nodes[1]
	claim := local.commonHead()
	claim.ExecutionRoot[0] ^= 1
	signed, err := local.node.Records().SignedHeaderAt(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.bootstrap(ctx, unpackHistory(t, "consensus"), 2); err != nil {
		t.Fatal(err)
	}
	parent := local.commonHead()
	info := peer.AddrInfo{ID: source.host.ID(), Addrs: source.host.Addrs()}
	if err := local.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	awaitRemoteHead(t, local.host, info.ID, source.commonHead())
	source.host.Handle(p2p.HeadersByRange, func(peer.ID, []byte) ([]byte, error) {
		return protocol.MarshalSSZ(&p2p.HeaderPage{First: 1, Head: claim, Headers: []protocol.SignedHeader{signed}})
	})
	exchange := local.headerExchange()
	if err := exchange.SyncPage(ctx, info.ID); !errors.Is(err, p2p.ErrInvalidHeaderPage) || local.node.Halted() || local.commonHead() != parent {
		t.Fatalf("matching signature with a false page tip: %v", err)
	}
	source.host.Handle(p2p.HeadersByRange, source.headerExchange().ServeRange)
	if err := exchange.SyncPage(ctx, info.ID); !errors.Is(err, consensus.ErrSafetyHalt) || !local.node.Halted() || local.commonHead() != parent {
		t.Fatalf("conflicting signed H1: %v", err)
	}
}
