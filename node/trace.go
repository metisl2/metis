package node

import (
	"context"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
)

func (n *History) ReplaySystemCalls(ctx context.Context, r *protocol.ReplayRecord) ([]execution.SystemCall, error) {
	replay, err := n.replayedNode(ctx, r.Header.Height-1)
	if err != nil {
		return nil, err
	}
	calls := []execution.SystemCall{}
	replay.frozen.TraceSystemCall = func(c execution.SystemCall) { calls = append(calls, c) }
	if _, err := replay.verifyFinalizedReplay(ctx, r); err != nil {
		return nil, err
	}
	return calls, nil
}
