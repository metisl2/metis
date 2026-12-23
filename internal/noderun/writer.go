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

type chainWriter struct{ service *service }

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

// apply runs under the coordinator, including all synchronous consequences.
// Only published history counts. A failure can leave a committed prefix or
// halt the node after publishing the final head of a range.
func (w chainWriter) apply(install func() error) (installResult, error) {
	s := w.service
	before := s.node.History().Head()
	err := install()
	view := s.node.History()
	result := installResult{Before: before, After: view.Head(), Halted: view.Halted()}
	if err == nil || result.advanced() || result.Halted || errors.Is(err, consensus.ErrSafetyHalt) {
		s.host.Update(s.node.RouteAuthority())
	}
	if err == nil || result.advanced() {
		s.active.Installed(result.After.H)
	}
	if result.advanced() {
		s.signalHistory()
	}
	return result, err
}

// A directory can install a prefix before the next file fails. Publish the
// observed progress once, under the same coordinator as online replay.
func (w chainWriter) replayDirectory(ctx context.Context, dir string, through uint64) error {
	s := w.service
	_, err := w.apply(func() error { return s.node.ReplayDirectory(ctx, dir, through, s.signer) })
	return err
}

// Recheck eligibility under the coordinator after preparing the attachment
// on a pinned history view. Pruning may only follow a successful attachment.
func (w chainWriter) attachFinalized(ctx context.Context, end uint64, attach func() error) error {
	s := w.service
	if s.node.Halted() || ctx.Err() != nil {
		return errors.New("signature maintenance stopped")
	}
	h := s.node.Head().H
	if h < end || h-end < s.retention.SignatureHistory {
		return errors.New("signature retention window changed")
	}
	_, err := w.apply(attach)
	return err
}

// replaceState has drained readers before granting this writer.
func (w chainWriter) rotateState(ctx context.Context, job *metisnode.StateRotation, target protocol.Head) error {
	s := w.service
	current, err := s.node.History().Records().InstalledHeadAt(target.H)
	if err != nil || current != target {
		return errors.Join(err, errors.New("installed recovery target changed before state rotation"))
	}
	publish := func() (func() error, error) { return s.node.PublishStateRotation(ctx, job) }
	_, err = w.apply(func() error {
		if s.pool != nil {
			return s.pool.SwitchState(publish)
		}
		cleanup, err := publish()
		if cleanup != nil {
			err = errors.Join(err, cleanup())
		}
		return err
	})
	return err
}
