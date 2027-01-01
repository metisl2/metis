package node

import (
	"bytes"
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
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

// storedReplay authenticates a retained unsigned row independently of state
// execution. The nil result selects the original signed record.
func (n *workingState) storedReplay(height uint64) ([]byte, error) {
	offline, err := n.cl.Has(storage.AuthenticatedReplayKey(height))
	if err != nil {
		return nil, err
	}
	var approved []byte
	if offline && (n.restoring == nil || n.restoring.at(height).unsigned) {
		approved, err = n.cl.Get(storage.AuthenticatedReplayKey(height))
		if err != nil || len(approved) != common.HashLength {
			return nil, errors.Join(err, errors.New("invalid Accepted replay identity"))
		}
	}
	raw, err := n.retainedReplay(height, observeHistory, approved)
	if err == nil && raw == nil && offline {
		return nil, errors.New("missing approved finalized publication for unsigned replay")
	}
	return raw, err
}

func replayApprovalMissing(err error) bool {
	return errors.Is(err, errObserverOnly) || errors.Is(err, publication.ErrSignatureAuthPending)
}

// Cold recovery and journal reconciliation must agree on the binding at
// each height. An approved offline opening or an independent proof can
// supply missing authority, but cannot excuse an invalid certificate.
func (n *workingState) retainedReplay(height uint64, use replayUse, approved []byte) ([]byte, error) {
	var denied error
	var raw []byte
	var binding common.Hash
	authorized := approved != nil
	if authorized {
		var err error
		raw, err = n.boundReplay(height, approved)
		if err != nil {
			return nil, err
		}
		binding = common.Hash(approved)
	}
	for _, final := range []bool{true, false} {
		key := storage.SignatureReplayKey(height)
		if final {
			key = storage.FinalizedReplayKey(height)
		}
		has, err := n.cl.Has(key)
		if err != nil {
			return nil, err
		}
		if !has {
			continue
		}
		id, digest, err := storage.ReadRangeReference(n.cl, key)
		if err != nil {
			return nil, err
		}
		if raw == nil {
			raw, err = n.boundReplay(height, digest[:])
			if err != nil {
				return nil, err
			}
			binding = digest
		} else if digest != binding {
			return nil, errors.New("installed replay references disagree on record identity")
		}
		// A missing standalone artifact cannot invalidate an approved
		// certificate. Its reference must still name the same replay.
		if !final && authorized {
			continue
		}
		err = n.checkRetainedRange(height, id, final, use)
		if final && replayApprovalMissing(err) {
			denied = err
			continue
		}
		if err != nil {
			return nil, err
		}
		authorized = true
	}
	if authorized {
		return raw, nil
	}
	return nil, denied
}

func (n *workingState) boundReplay(height uint64, ref []byte) ([]byte, error) {
	data, err := storage.ReadRequired(n.cl, storage.ReplayKey(height))
	if err != nil {
		return nil, err
	}
	hash, err := protocol.ReplayRecordHash(height, data)
	if err != nil || !bytes.Equal(ref, hash[:]) {
		return nil, errors.New("authenticated replay record differs from installed identity")
	}
	return data, nil
}

// verifyStoredTransition opens a jointly committed height from its original
// signed record or from its accepted replay identity.
func (n *workingState) verifyStoredTransition(ctx context.Context, height uint64) (transition, *protocol.ReplayRecord, error) {
	data, err := n.storedReplay(height)
	if err != nil {
		return transition{}, nil, err
	}
	if data != nil {
		var input protocol.ReplayRecord
		if err := protocol.UnmarshalSSZ(&input, data); err != nil {
			return transition{}, nil, err
		}
		next, err := n.verifyAcceptedReplay(ctx, &input)
		return next, &input, err
	}
	data, err = storage.ReadSignedRecord(n.cl, height)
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
	signing    bool
	denied     error
}

// Reconciliation can require both ranges at each height. Keep each verified
// interval so alternating uses do not re-read both entire ranges per record.
func (c *replayCursor) rangeCache(finalized bool) *retainedRange {
	if finalized {
		return &c.finalityRange
	}
	return &c.signatureRange
}

func (n *workingState) checkRetainedRange(height uint64, id common.Hash, finalized bool, use replayUse) error {
	r := n.rangeCache(finalized)
	if r.id != id || r.start == 0 {
		opened, err := n.openRetainedRange(id, finalized)
		if err != nil {
			return err
		}
		*r = opened
	}
	if height < r.start || height > r.end {
		return errors.New("height outside retained evidence")
	}
	if r.denied != nil {
		return r.denied
	}
	if use == reconcileSigner && finalized && !r.signing {
		return errObserverOnly
	}
	return nil
}

func (v *History) verifyInstalledFinality(f *finalizedRangeEvidence) (bool, error) {
	anchor := protocol.StateAnchor{BlockAnchor: f.Record.Head, Outbox: *f.Record.Outbox}
	if _, match, err := v.MatchAnchor(anchor); err != nil || match != AnchorMatched {
		return false, errors.Join(err, errors.New("retained finalized endpoint differs from installed history"))
	}
	return v.coordinator.verifyFinality(v.image, f)
}

func (n *workingState) openRetainedRange(id common.Hash, finalized bool) (retainedRange, error) {
	r := retainedRange{id: id}
	var f *finalizedRangeEvidence
	var j protocol.SignaturePublicValues
	var err error
	if finalized {
		cert, errRead := readFinalizedCertificate(n.cl, n.image.NetworkInstanceID(), id)
		if errRead != nil {
			return r, errRead
		}
		f = &cert
		if r.signing, err = n.verifyInstalledFinality(f); err != nil {
			if !errors.Is(err, publication.ErrSignatureAuthPending) {
				return r, err
			}
			// The opening was authenticated before checking the program.
			// Still verify the complete journal and its range before fallback.
			r.denied = err
		}
		j, err = f.journal(n.image.Schedule)
	} else {
		j, err = n.proofJournal(id)
	}
	if err != nil {
		return r, err
	}
	if err := n.checkReplayBindings(j, f, nil); err != nil {
		return r, err
	}
	r.start, r.end = j.StartHeight, j.EndHeight
	return r, nil
}

func (n *workingState) proofJournal(id common.Hash) (protocol.SignaturePublicValues, error) {
	var empty protocol.SignaturePublicValues
	raw, err := storage.ReadRequired(n.cl, signatureArtifactKey(id))
	if err != nil {
		return empty, err
	}
	var a protocol.ProofArtifact
	if err := protocol.UnmarshalSSZ(&a, raw); err != nil {
		return empty, err
	}
	actual, err := a.ID()
	if err != nil || actual != id || a.Kind != protocol.SignatureRangeProof {
		return empty, errors.New("retained signature proof mismatch")
	}
	return protocol.ParseSignaturePublicValues(a.PublicValues)
}

// A local digest can detect a changed row but cannot authenticate that row.
// Reconstruct the ordered commitments once per replay cursor. Only a synced
// intent can select a suffix that is still in the installation log.
func (n *workingState) checkReplayBindings(j protocol.SignaturePublicValues, f *finalizedRangeEvidence, pending *rangeInstallIntent) error {
	if j.NetworkInstanceID != n.image.NetworkInstanceID() || j.StartHeight == 0 || j.EndHeight < j.StartHeight {
		return errors.New("retained evidence outside the installed network or history")
	}
	load := func(h uint64) (protocol.ReplayRecord, error) {
		var r protocol.ReplayRecord
		var raw []byte
		var err error
		if pending != nil && h > pending.Parent.H && h <= pending.StagedThrough {
			step, e := readEvidenceStep(n.cl, h)
			raw, err = step.Record, e
		} else {
			raw, err = storage.ReadRequired(n.cl, storage.ReplayKey(h))
		}
		if err != nil {
			return r, err
		}
		err = protocol.UnmarshalSSZ(&r, raw)
		return r, err
	}
	if base := n.historyBase; base != nil && j.StartHeight <= base.Head.H {
		// A Signature proof can straddle an imported checkpoint. Admission
		// replayed from Genesis. Only the suffix is available after reboot.
		if f != nil || j.StartHeight != 1 || j.EndHeight <= base.Head.H || j.ParentBlockID != n.image.Commitments.GenesisBlockID {
			return errors.New("missing authenticated snapshot prefix")
		}
		m, err := da.SummarizeReplayRange(base.Head.H+1, j.EndHeight, load, n.image.Schedule)
		if err != nil || m.NetworkInstanceID != j.NetworkInstanceID || m.ParentBlockID != base.Head.BlockID || m.LastBlockID != j.LastBlockID || n.image.Schedule.VersionAt(m.StartExecutionTime) != j.ProtocolVersion {
			return errors.Join(err, errors.New("invalid retained snapshot suffix"))
		}
		return nil
	}
	summaries, err := summarizeSpans(j, evidenceSpans(j, f), load, n.image.Schedule)
	if err != nil {
		return err
	}
	return checkEvidenceSummaries(j, f, summaries)
}
