package noderun

import (
	"context"
	"errors"

	"golang.org/x/sync/semaphore"

	"github.com/metisl2/metis/consensus"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// A chain is opened under its service's coordinator. The node also uses it
// to publish verifier updates and to retain conflicts discovered by readers.
type liveChain struct {
	stateGeneration *semaphore.Weighted
	mu              metisnode.Coordinator
	node            *metisnode.Node
}

type chainWriter struct{ *service }

func (s *service) withWriter(fn func(chainWriter) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return context.Canceled
	}
	return fn(chainWriter{s})
}

type installResult struct {
	Before, After protocol.Head
	Halted        bool
}

func (r installResult) advanced() bool { return r.After.H > r.Before.H }

func (r installResult) refreshRoutes(err error) bool {
	return err == nil || r.advanced() || r.Halted || errors.Is(err, consensus.ErrSafetyHalt)
}

// apply runs under the coordinator, including all synchronous consequences.
// Only published history counts. A failure can leave a committed prefix or
// halt the node after publishing the final head of a range.
func (w chainWriter) apply(install func() error) (installResult, error) {
	before := w.node.History().Head()
	err := install()
	view := w.node.History()
	result := installResult{Before: before, After: view.Head(), Halted: view.Halted()}
	if result.refreshRoutes(err) {
		w.host.Update(w.node.RouteAuthority())
	}
	if err == nil || result.advanced() {
		w.active.Installed(result.After.H)
	}
	if result.advanced() {
		w.signalHistory()
	}
	return result, err
}
