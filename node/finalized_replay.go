package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// ApplyAcceptedReplay runs one height in a disposable recovery workspace.
// The caller must authenticate the specific Accepted publication and its
// complete carrier, then compare the full replayed range to the Accepted
// post-anchor. Only finalized recovery can install the workspace durably.
func (n *Node) ApplyAcceptedReplay(ctx context.Context, replay *protocol.ReplayRecord) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	auction, err := storage.ReadObservedAuction(n.cl, n.image.Schedule)
	if err != nil {
		return err
	}
	if n.observed != nil || auction != nil || replay.Header.Height != n.head.H+1 {
		return errors.New("accepted replay requires the next height in an offline workspace")
	}
	pending, err := storage.PendingRecord(n.cl)
	if err != nil {
		return err
	}
	if pending != nil {
		return errors.New("pending native commit in accepted replay workspace")
	}
	next, err := n.working().verifyAcceptedReplay(ctx, replay)
	if err != nil {
		return err
	}
	if err := n.installExecution(next); err != nil {
		return err
	}
	return n.publish(next, replay.BuildContext().PublicationPlan, replay, nil)
}

func (n *workingState) verifyAcceptedReplay(ctx context.Context, r *protocol.ReplayRecord) (transition, error) {
	result, err := n.verificationRound().ReplayConditional(ctx, r)
	if err != nil {
		return transition{}, err
	}
	return n.transitionFrom(r.BuildContext().PublicationPlan, result)
}

// verifyStoredTransition opens a jointly committed height from its original
// signed record or from its accepted replay identity.
func (n *workingState) verifyStoredTransition(ctx context.Context, height uint64) (transition, *protocol.ReplayRecord, error) {
	for kind, key := range [][]byte{storage.AuthenticatedReplayKey(height), storage.SignatureReplayKey(height), storage.FinalizedReplayKey(height)} {
		has, err := n.cl.Has(key)
		if err != nil {
			return transition{}, nil, err
		}
		if !has {
			continue
		}
		ref, err := n.cl.Get(key)
		if err != nil {
			return transition{}, nil, err
		}
		if kind == 0 && n.restoring != nil && !n.restoring.at(height).unsigned {
			return transition{}, nil, errors.New("missing approved finalized publication for unsigned replay")
		}
		if kind != 0 {
			if len(ref) != 2*common.HashLength {
				return transition{}, nil, errors.New("invalid range evidence reference")
			}
			if err := n.checkRetainedRange(height, common.Hash(ref[:common.HashLength]), kind == 2); err != nil {
				return transition{}, nil, err
			}
			ref = ref[common.HashLength:]
		}
		data, err := n.cl.Get(storage.ReplayKey(height))
		if err != nil {
			return transition{}, nil, err
		}
		hash, err := protocol.ReplayRecordHash(height, data)
		if err != nil || !bytes.Equal(ref, hash[:]) {
			return transition{}, nil, errors.New("authenticated replay record differs from installed identity")
		}
		var input protocol.ReplayRecord
		if err := protocol.UnmarshalSSZ(&input, data); err != nil {
			return transition{}, nil, err
		}
		next, err := n.verifyAcceptedReplay(ctx, &input)
		return next, &input, err
	}
	data, err := storage.ReadSignedRecord(n.cl, height)
	if err != nil {
		return transition{}, nil, err
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		return transition{}, nil, err
	}
	// Recover the original obligation before selecting the Result signing policy.
	if err := n.image.Schedule.CheckProduction(r.BuildContext(), r.Open.Attempt); err != nil {
		return transition{}, nil, err
	}
	result, err := n.verificationRound().Verify(ctx, r)
	if err != nil {
		return transition{}, nil, err
	}
	next, err := n.transitionFrom(r.BuildContext().PublicationPlan, result.Successor)
	if err != nil {
		return transition{}, nil, err
	}
	input, err := r.ReplayInputs()
	return next, &input, err
}

type retainedRange struct {
	id         common.Hash
	start, end uint64
	finalized  bool
}

func (n *workingState) checkRetainedRange(height uint64, id common.Hash, finalized bool) error {
	r := n.replayEvidence
	if r.id != id || r.finalized != finalized || r.start == 0 {
		r = retainedRange{id: id, finalized: finalized}
		if finalized {
			raw, err := n.cl.Get(finalityEvidenceKey(id))
			if err != nil {
				return err
			}
			var f finalizedRangeEvidence
			if err := json.Unmarshal(raw, &f); err != nil {
				return err
			}
			first, last, err := f.span()
			if err != nil || f.Record.ID != id || f.Record.RegisteredID == (common.Hash{}) || f.Route == (common.Hash{}) {
				return errors.Join(err, errors.New("retained finalized evidence mismatch"))
			}
			r.start, r.end = first.StartHeight, last.EndHeight
		} else {
			raw, err := n.cl.Get(signatureArtifactKey(id))
			if err != nil {
				return err
			}
			var a protocol.ProofArtifact
			if err := protocol.UnmarshalSSZ(&a, raw); err != nil {
				return err
			}
			actual, err := a.ID()
			if err != nil || actual != id || a.Kind != protocol.SignatureRangeProof {
				return errors.New("retained signature proof mismatch")
			}
			j, err := protocol.ParseSignaturePublicValues(a.PublicValues)
			if err != nil {
				return err
			}
			r.start, r.end = j.StartHeight, j.EndHeight
		}
		n.replayEvidence = r
	}
	if height < r.start || height > r.end {
		return errors.New("height outside retained evidence")
	}
	return nil
}
