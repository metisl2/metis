package node

import (
	"context"
	"errors"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// ApplyFinalizedReplay runs one height in a disposable, offline recovery
// workspace. The caller must authenticate the specific Accepted publication and
// the complete carrier before calling. Publish the workspace only after checking
// the complete range against its Accepted post-anchor.
func (n *Node) ApplyFinalizedReplay(ctx context.Context, replay *protocol.ReplayRecord) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if n.observed != nil || replay.Header.Height != n.head.H+1 {
		return errors.New("finalized replay requires the next height in an offline workspace")
	}
	pending, err := storage.PendingRecord(n.cl)
	if err != nil {
		return err
	}
	if pending != nil {
		return errors.New("pending native commit in finalized replay workspace")
	}
	next, err := n.verifyFinalizedReplay(ctx, replay)
	if err != nil {
		return err
	}
	data, err := protocol.MarshalSSZ(replay)
	if err != nil {
		return err
	}
	if err := n.installExecution(next); err != nil {
		return err
	}
	return n.publish(next, replay.Open.PublicationPlan, storage.AuthenticatedReplayKey(next.head.H), data)
}

func (n *Node) verifyFinalizedReplay(ctx context.Context, r *protocol.ReplayRecord) (transition, error) {
	result, err := n.verificationRound().ReplayAccepted(ctx, r, protocol.BlockIDDomain(n.profile.BlockDomain))
	if err != nil {
		return transition{}, err
	}
	return n.verifiedTransition(r.Open.PublicationPlan, result)
}

// verifyStoredTransition opens a jointly committed height from its original
// signed record or from the separate authenticated replay record store.
func (n *Node) verifyStoredTransition(ctx context.Context, height uint64) (transition, error) {
	key := storage.AuthenticatedReplayKey(height)
	has, err := n.cl.Has(key)
	if err != nil {
		return transition{}, err
	}
	if has {
		data, err := n.cl.Get(key)
		if err != nil {
			return transition{}, err
		}
		var input protocol.ReplayRecord
		if err := protocol.UnmarshalSSZ(&input, data); err != nil {
			return transition{}, err
		}
		return n.verifyFinalizedReplay(ctx, &input)
	}
	data, err := n.cl.Get(storage.RecordKey(height))
	if err != nil {
		return transition{}, err
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		return transition{}, err
	}
	return n.verify(ctx, r)
}
