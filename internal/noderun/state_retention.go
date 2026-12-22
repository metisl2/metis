package noderun

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/sync/semaphore"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source/checkpoint"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	chainsnapshot "github.com/metisl2/metis/snapshot"
)

func (s *service) maintainState(ctx context.Context) error {
	if s.retention.CLState == 0 {
		return nil
	}
	if len(s.archives) != 2 {
		return errPruneArchives
	}
	if s.retention.FinalityEvidence == "" {
		return fmt.Errorf("%w: waiting for configured checkpoint evidence and settlement route", errMaintenanceWaiting)
	}
	view := s.node.History()
	head := view.Head()
	if head.H < s.retention.CLState || head.E < s.retention.State {
		return nil
	}
	if !s.pruning.CompareAndSwap(false, true) {
		return errPruneBusy
	}
	defer s.pruning.Store(false)
	settlement, err := view.SettlementView()
	if err != nil {
		return err
	}
	hLimit := head.H - s.retention.CLState
	eLimit := head.E - s.retention.State
	return s.rotateFinalizedState(ctx, view, settlement.FinalizedRecords, hLimit, eLimit)
}

// Configured evidence can arrive after the node starts.
func evidenceReadError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return errors.Join(errMaintenanceWaiting, err)
	}
	return err
}

func (s *service) rotateFinalizedState(ctx context.Context, view *metisnode.History, records []protocol.FinalizedRange, hLimit, eLimit uint64) error {
	base := view.StateAnchor()
	minStep := max(uint64(1), s.retention.CLState/2)
	candidates := slices.Clone(records)
	slices.SortFunc(candidates, func(a, b protocol.FinalizedRange) int {
		return cmp.Compare(b.Head.H, a.Head.H)
	})
	var blocked error
	for _, item := range candidates {
		h := item.Head
		if h.H > hLimit || h.E > eLimit || h.H <= base.H || h.H-base.H < minStep {
			continue
		}
		if item.RegisteredID == (common.Hash{}) {
			blocked = fmt.Errorf("%w: waiting for independently verified registry checkpoint ID", errMaintenanceWaiting)
			continue
		}
		route, err := jsonfile.Read[checkpoint.AcceptedRoute](s.retention.SettlementRoute)
		if err != nil {
			return evidenceReadError(err)
		}
		reg, err := jsonfile.Read[checkpoint.Registration](filepath.Join(s.retention.FinalityEvidence, item.RegisteredID.Hex()+".registration.json"))
		if err != nil {
			blocked = evidenceReadError(err)
			continue
		}
		evidence, err := jsonfile.Read[checkpoint.AcceptedEvidence](filepath.Join(s.retention.FinalityEvidence, item.ID.Hex()+"."+item.RegisteredID.Hex()+".evidence.json"))
		if err != nil {
			blocked = evidenceReadError(err)
			continue
		}
		trust := chainsnapshot.Trust{Route: route, RegisteredID: item.RegisteredID, HistoryVersion: item.HistoryVersion, AcceptedID: item.ID}
		verified, err := view.VerifyStateCheckpoint(trust, reg, evidence)
		if err != nil || verified.BlockAnchor() != h {
			blocked = errors.Join(err, errors.New("checkpoint differs from installed finalized record"))
			continue
		}
		target := view.Head()
		if err := s.verifyRotationArchives(ctx, view, trust, verified, target); err != nil {
			return err
		}
		job, err := view.PrepareStateRotation(ctx, trust, reg, evidence)
		if err != nil {
			return err
		}
		return errors.Join(s.publishStateRotation(ctx, job, target), job.Close())
	}
	if blocked != nil {
		return blocked
	}
	return fmt.Errorf("%w: waiting for an eligible finalized checkpoint and dual-archive recovery coverage", errMaintenanceWaiting)
}

// A reader takes one unit. A writer takes the entire generation and
// queues ahead of later readers, as with RWMutex, but waits are cancellable.
const stateWriterWeight = math.MaxInt64

func newStateGeneration() *semaphore.Weighted {
	return semaphore.NewWeighted(stateWriterWeight)
}

func (c *liveChain) pin(ctx context.Context) (func(), error) {
	if err := c.stateGeneration.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	return func() { c.stateGeneration.Release(1) }, nil
}

func (c *liveChain) openRPCState(ctx context.Context) (metisrpc.InstalledView, func(), error) {
	release, err := c.pin(ctx)
	if err != nil {
		return nil, nil, err
	}
	return c.node.InstalledView(), release, nil
}

func (c *liveChain) pinnedHistory() (*metisnode.History, func()) {
	release, _ := c.pin(context.Background())
	return c.node.History(), release
}

// Exclude state readers before entering the installation critical section.
// A pinned reader may itself need the coordinator to publish a conflict.
func (s *service) replaceState(ctx context.Context, operation string, fn func(chainWriter) error) error {
	start := time.Now()
	if err := s.stateGeneration.Acquire(ctx, stateWriterWeight); err != nil {
		return err
	}
	defer s.stateGeneration.Release(stateWriterWeight)
	if s.metrics != nil {
		s.metrics.StateDrain.WithLabelValues(operation).Observe(time.Since(start).Seconds())
	}
	return s.withWriter(fn)
}

func (s *service) publishStateRotation(ctx context.Context, job *metisnode.StateRotation, target protocol.Head) error {
	return s.replaceState(ctx, "rotation", func(w chainWriter) error {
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
	})
}
