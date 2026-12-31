package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/metisl2/metis/internal/replay/settled"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

type replayResult struct {
	VerifiedThrough  uint64
	TargetAcceptedID common.Hash
	CommonHead       protocol.Head
	Gap              *settled.Gap `json:",omitempty"`
}

const replayCheckpointFile = "da-replay-checkpoint.json"

// replayCheckpoint is the finalized replay cursor: an Accepted endpoint the
// installed history was compared with. It is saved only at the end of a
// settlement. The end of a Batch inside a settlement has no Accepted record to
// compare with and is never recorded as verified.
type replayCheckpoint struct {
	AcceptedID common.Hash
	Head       protocol.Head
}

func Finalized(ctx context.Context, out io.Writer, image *genesis.Image, dir, history, snapshot string, resume bool, settlements []publication.Settlement, sources BlobSources) (err error) {
	proof, err := publication.Prefix(image, settlements)
	if err != nil {
		return err
	}
	stage, err := newReplayWorkspace(ctx, dir, image, resume, snapshot)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stage.close()) }()
	n := stage.node
	last := settlements[len(settlements)-1]
	result := replayResult{TargetAcceptedID: last.AcceptedID, CommonHead: n.Head(), VerifiedThrough: n.Head().H}
	defer func() { err = errors.Join(err, json.NewEncoder(out).Encode(result)) }()
	through := result.VerifiedThrough
	checkpointPath := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
	if resume || snapshot != "" {
		if snapshot != "" {
			result.CommonHead, result.VerifiedThrough = n.Records().GenesisHead(), 0
		}
		all := settlements
		settlements, through, err = resumeReplay(n, checkpointPath, settlements, snapshot != "")
		if err != nil {
			return err
		}
		if snapshot == "" {
			result.VerifiedThrough = through
		}
		if gap := checkResumedHistory(ctx, n, history, all[:len(all)-len(settlements)]); gap != nil {
			result.Gap = gap
			return gap
		}
	}
	for _, settlement := range settlements {
		head, gap := replayToCheckpoint(ctx, image, n, history, checkpointPath, settlement, sources)
		if gap != nil {
			gap.Cause = finalizedFailure(n, settlement, gap.Cause)
			result.Gap = gap
			return gap
		}
		through = head.H
	}
	head := n.Head()
	missing, err := n.History().MissingReplayPublicKeys()
	if err != nil {
		return err
	}
	if len(missing) != 0 {
		result.Gap = &settled.Gap{Height: head.H, BatchID: last.Batches[len(last.Batches)-1].BatchID, Cause: fmt.Errorf("missing registered public key %s", missing[0].KeyID)}
		return result.Gap
	}
	if len(settlements) != 0 || snapshot != "" {
		if err = n.BindRecovery(ctx, proof, last.AcceptedID); err != nil {
			result.Gap = &settled.Gap{Height: last.Accepted.H, BatchID: last.Batches[len(last.Batches)-1].BatchID, Cause: err}
			return result.Gap
		}
		if err = stage.publish(ctx); err != nil && !stage.published {
			return err
		}
	}
	result.CommonHead, result.VerifiedThrough = head, through
	return err
}

// A verified checkpoint can skip Blob reads. Any supplied openings for
// locally retained heights still have to agree with native history.
func checkResumedHistory(ctx context.Context, n *metisnode.Node, history string, prefix []publication.Settlement) *settled.Gap {
	if history == "" {
		return nil
	}
	base, _ := n.SnapshotHead()
	for _, previous := range prefix {
		if previous.Accepted.H <= base.H {
			continue
		}
		for _, b := range previous.Batches {
			if gap := settled.CheckOverlap(ctx, n, history, b); gap != nil {
				return gap
			}
		}
	}
	return nil
}

// Only Finalized has authenticated the complete publication prefix. A Safe
// view, unavailable opening or saved cursor alone cannot establish a halt.
func finalizedFailure(n *metisnode.Node, settlement publication.Settlement, cause error) error {
	conflict, ok := errors.AsType[*settled.Conflict](cause)
	if !ok {
		return cause
	}
	proof, err := settlement.FinalizedEvidence()
	if err != nil || proof == nil {
		return errors.Join(cause, err)
	}
	raw, err := json.Marshal(struct {
		Proof       *publication.Evidence
		Conflict    *settled.Conflict
		Publication publication.Settlement
	}{proof, conflict, settlement})
	if err != nil {
		return errors.Join(cause, err)
	}
	return errors.Join(cause, n.HaltSettlement(raw))
}

// The verified prefix can overlap a snapshot or a state rotation before
// the saved cursor. Compare those identities even if the state roots agree.
func checkFinalizedCheckpoints(n *metisnode.Node, settlements []publication.Settlement) error {
	history := n.History()
	trust, ok := history.StateCheckpointTrust()
	if !ok {
		return nil
	}
	base, _ := history.SnapshotHead()
	through := history.StateAnchor().H
	for _, publication := range settlements {
		h := publication.Accepted.H
		if h < base.H {
			continue
		}
		if h > through {
			break
		}
		original, err := history.ConflictingCheckpointID(h, publication.AcceptedID)
		if err != nil {
			return err
		}
		if original == nil {
			continue
		}
		// A record verified for a different instance cannot establish
		// a conflict against this checkpoint.
		if err := publication.Accepted.CheckID(trust.Route, publication.AcceptedID); err != nil {
			return fmt.Errorf("finalized record at H%d differs from checkpoint route: %w", h, err)
		}
		// Keep block and Outbox evidence for a state mismatch. Even if
		// those openings are unavailable, the two IDs already conflict.
		local, err := settled.Endpoint(n, publication)
		conflict, ok := errors.AsType[*settled.Conflict](err)
		if !ok {
			conflict = &settled.Conflict{Height: h, PublishedBlockID: publication.Accepted.BlockID,
				Reason: fmt.Sprintf("conflicting finalized AcceptedID at H%d", h)}
			if err == nil {
				conflict.InstalledHead, conflict.InstalledBlockID = &local, local.BlockID
			}
			err = errors.Join(err, conflict)
		}
		conflict.InstalledAcceptedID = original
		return finalizedFailure(n, publication, err)
	}
	return nil
}

// resumeReplay returns the settlements after the saved cursor. The cursor is
// always an Accepted endpoint, so it matches the end of one settlement and
// never a Batch inside one. Heights installed past it are compared with the
// accepted replay inputs again when the following settlement is replayed.
func resumeReplay(n *metisnode.Node, path string, settlements []publication.Settlement, seedSnapshot bool) ([]publication.Settlement, uint64, error) {
	if err := checkFinalizedCheckpoints(n, settlements); err != nil {
		return nil, 0, err
	}
	if n.Head().H > settlements[len(settlements)-1].Accepted.H {
		return nil, 0, errors.New("destination is ahead of the finalized target")
	}
	if seedSnapshot {
		base, ok := n.SnapshotHead()
		trust, trusted := n.StateCheckpointTrust()
		if !ok || !trusted || n.Head() != base {
			return nil, 0, errors.New("snapshot seed must end at its authenticated snapshot anchor")
		}
		if err := saveReplayCheckpoint(filepath.Dir(path), path, replayCheckpoint{trust.AcceptedID, base}); err != nil {
			return nil, 0, err
		}
	}
	saved, err := jsonfile.Read[replayCheckpoint](path)
	if errors.Is(err, os.ErrNotExist) {
		// An offline signed import has no DA cursor. Compare its retained
		// prefix against the finalized carriers before recording one.
		if _, ok := n.SnapshotHead(); ok {
			return nil, 0, errors.New("snapshot has no authenticated replay checkpoint")
		}
		return settlements, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	for i, settlement := range settlements {
		if settlement.Accepted.H != saved.Head.H {
			continue
		}
		// The saved cursor alone cannot establish a conflict. Compare
		// the installed anchor even when the cursor names another ID.
		actual, err := settled.Endpoint(n, settlement)
		if err != nil || actual != saved.Head {
			return nil, 0, errors.Join(finalizedFailure(n, settlement, err), errors.New("replay checkpoint differs from installed history"))
		}
		if settlement.AcceptedID != saved.AcceptedID {
			break
		}
		if settlement.Finalized() {
			base, _ := n.SnapshotHead()
			for _, prior := range settlements[:i+1] {
				if prior.Accepted.H > base.H && !n.Recovered(prior.Accepted.H, prior.AcceptedID) {
					return nil, 0, errors.New("replay checkpoint lacks complete authenticated intervals")
				}
			}
		}
		return settlements[i+1:], actual.H, nil
	}
	return nil, 0, errors.New("replay checkpoint does not belong to the requested finalized history")
}

// replayToCheckpoint replays one settlement and then saves the cursor at its
// Accepted endpoint. The cursor moves only once every Batch is replayed and
// the endpoint matches Accepted, so a run that stops between two Batches of a
// settlement resumes from the previous settlement.
func replayToCheckpoint(ctx context.Context, image *genesis.Image, n *metisnode.Node, history, checkpointPath string, settlement publication.Settlement, sources BlobSources) (protocol.Head, *settled.Gap) {
	head, gap := settled.Restore(ctx, image, n, history, settlement, sources.reader(ctx, image.SourceAuthority()))
	if gap != nil {
		return head, gap
	}
	if err := saveReplayCheckpoint(filepath.Dir(checkpointPath), checkpointPath, replayCheckpoint{settlement.AcceptedID, head}); err != nil {
		return head, &settled.Gap{Height: head.H, BatchID: settlement.Batches[len(settlement.Batches)-1].BatchID, Cause: err}
	}
	return head, nil
}

func saveReplayCheckpoint(dir, target string, checkpoint replayCheckpoint) error {
	file, err := os.CreateTemp(dir, ".da-replay-checkpoint-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if err := errors.Join(json.NewEncoder(file).Encode(checkpoint), file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), target); err != nil {
		return err
	}
	parent, err := os.Open(dir) // #nosec G304 -- the operator selects the offline destination.
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}
