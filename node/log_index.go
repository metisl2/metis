package node

import (
	"context"
	"log/slog"

	"github.com/ethereum/go-ethereum/core/filtermaps"

	"github.com/metisl2/metis/internal/telemetry"
)

// StartLogIndex enables background indexing for a node that serves execution RPC.
func (n *Node) StartLogIndex() { n.ConfigureLogIndex(context.Background(), 0, false) }

func (n *Node) ConfigureLogIndex(ctx context.Context, history uint64, disabled bool) {
	n.runtime.coordinator.Lock()
	defer n.runtime.coordinator.Unlock()

	if n.runtime.logIndex.Load() != nil {
		return
	}
	view := n.InstalledView()
	target := view.LogIndexView()
	if target == nil {
		telemetry.Log(ctx, slog.LevelWarn, "log index unavailable", "execution_height", view.Head().E)
		return
	}
	index, err := filtermaps.NewFilterMaps(n.el, target, view.LogIndexCutoff(), 0, filtermaps.DefaultParams, filtermaps.Config{
		History:  history,
		Disabled: disabled,
	})
	if err != nil {
		telemetry.Log(ctx, slog.LevelWarn, "log index initialization failed", "execution_height", view.Head().E)
		return
	}
	index.Start()
	n.runtime.logDisabled.Store(disabled)
	n.runtime.logIndex.Store(index)
}
