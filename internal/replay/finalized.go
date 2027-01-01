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
	stage, err := newReplayWorkspace(ctx, dir, image, resume, snapshot)
	if err != nil {
		return err
	}
	var result replayResult
	defer func() {
		// A closed stdout can terminate the process. Complete the durable
		// handoff before reporting either progress or an authenticated gap.
		cleanup, closeErr := stage.finish()
		if cleanup != nil {
			defer func() { err = errors.Join(err, cleanup()) }()
		}
		err = errors.Join(err, closeErr)
		if closeErr == nil && (err == nil || result.Gap != nil) {
			err = errors.Join(err, json.NewEncoder(out).Encode(result))
		}
	}()
	n := stage.node
	proof, err := n.CheckRecoveryEndpoints(settlements)
	if err != nil {
		return err
	}
	last := settlements[len(settlements)-1]
	result = replayResult{TargetAcceptedID: last.AcceptedID, CommonHead: n.Head()}
	through := result.VerifiedThrough
	checkpointPath := filepath.Join(stage.dir, "genesis", replayCheckpointFile)
	if resume || snapshot != "" {
		if snapshot != "" {
			result.CommonHead, result.VerifiedThrough = n.Records().GenesisHead(), 0
		}
		all := settlements
		settlements, through, err = resumeReplay(ctx, n, checkpointPath, settlements, snapshot != "")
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

// resumeReplay returns the settlements after the saved cursor. The cursor is
// always an Accepted endpoint, so it matches the end of one settlement and
// never a Batch inside one. Heights installed past it are compared with the
// accepted replay inputs again when the following settlement is replayed.
func resumeReplay(ctx context.Context, n *metisnode.Node, path string, settlements []publication.Settlement, seedSnapshot bool) ([]publication.Settlement, uint64, error) {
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
		// The authenticated endpoints have already been compared. A saved
		// cursor can select a matching one but supplies no finality itself.
		actual, err := n.Records().WithContext(ctx).InstalledHeadAt(saved.Head.H)
		if err != nil || actual != saved.Head {
			return nil, 0, errors.Join(err, errors.New("replay checkpoint differs from installed history"))
		}
		if settlement.AcceptedID != saved.AcceptedID {
			break
		}
		if settlement.Finalized() {
			if err := checkRecoveredIntervals(ctx, n, settlements[:i+1]); err != nil {
				return nil, 0, err
			}
		}
		return settlements[i+1:], actual.H, nil
	}
	return nil, 0, errors.New("replay checkpoint does not belong to the requested finalized history")
}

// A valid cursor cannot stand in for the local records it would skip.
func checkRecoveredIntervals(ctx context.Context, n *metisnode.Node, prior []publication.Settlement) error {
	base, _ := n.SnapshotHead()
	for _, s := range prior {
		if s.Accepted.H <= base.H {
			continue
		}
		if err := n.CheckRecovered(ctx, s.Accepted.H, s.AcceptedID); err != nil {
			return fmt.Errorf("replay checkpoint lacks complete authenticated intervals: %w", err)
		}
	}
	return nil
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
	return publishReplayFile(dir, filepath.Base(target), func(f *os.File) error {
		return json.NewEncoder(f).Encode(checkpoint)
	})
}
