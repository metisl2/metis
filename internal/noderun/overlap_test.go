package noderun

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/p2p"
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
	refresh := make(chan struct{}, 1)
	source.host.SetStreamHandler("/metis/status/1.0.0", func(st network.Stream) {
		select {
		case refresh <- struct{}{}:
		default:
		}
		_ = st.Reset()
	})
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
	if err := local.syncTarget(ctx, info, claim.Head, nil); err == nil {
		t.Error("Core accepted inconsistent H1")
	}
	select {
	case <-refresh:
	case <-time.After(3 * time.Second):
		t.Fatal("Public missed H1 mismatch after installing H2")
	}
}
