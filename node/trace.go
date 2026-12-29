package node

import (
	"context"

	"github.com/metisl2/metis/execution"
)

func (n *History) ReplaySystemCalls(ctx context.Context, height uint64) ([]execution.SystemCall, error) {
	replay, err := n.replayedNode(ctx, height-1)
	if err != nil {
		return nil, err
	}
	calls := []execution.SystemCall{}
	replay.frozen.TraceSystemCall = func(c execution.SystemCall) { calls = append(calls, c) }
	// Trace only the last transition, with the same installed evidence and
	// Accepted endpoint checks as the prefix.
	if err := replay.replayTo(ctx, height, nil); err != nil {
		return nil, err
	}
	return calls, nil
}
