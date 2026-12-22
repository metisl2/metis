package publication

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

// A frozen proof binds the exact staged bytes to the installed anchor.
type frozenEvidence struct {
	Snapshot indexer.Snapshot
	Root     bridge.RootIdentity
	Proof    bridge.RootProof
	Record   []byte
}

// The checkpoint is a witness for archival eligibility, not part of a RootRef.
func nativeRecord(work string, image *genesis.Image, id common.Hash) (l1sync.FinalizedAccepted, error) {
	dir := filepath.Join(work, "accepted-finality")
	names, err := filepath.Glob(filepath.Join(dir, id.Hex()+".*.evidence.json"))
	if err != nil {
		return l1sync.FinalizedAccepted{}, err
	}
	var faults []error
	for _, name := range names {
		var cp common.Hash
		if err := cp.UnmarshalText([]byte(strings.Split(filepath.Base(name), ".")[1])); err != nil {
			continue
		}
		post, err := l1sync.NativeAccepted(filepath.Join(work, "route.json"), dir, image, id, cp)
		if err == nil {
			return post, nil
		}
		faults = append(faults, err)
	}
	return l1sync.FinalizedAccepted{}, errors.Join(append(faults, fmt.Errorf("missing authenticated Accepted evidence for %s", id))...)
}

func (f frozenEvidence) verifyArchive(work string, image *genesis.Image) error {
	final, err := nativeRecord(work, image, f.Proof.AcceptedID)
	if err != nil {
		return err
	}
	if final.Record().H != f.Snapshot.Head.H {
		return errors.New("staged height differs from verified Accepted")
	}
	if err := f.Snapshot.MatchFinalized(final); err != nil {
		return err
	}
	return f.verify(image, final.Record())
}

func (f frozenEvidence) verifyLive(image *genesis.Image, post checkpoint.VerifiedAccepted) error {
	if err := f.Snapshot.MatchAccepted(post); err != nil {
		return err
	}
	return f.verify(image, post)
}

func (f frozenEvidence) verify(image *genesis.Image, post checkpoint.VerifiedAccepted) error {
	p := f.Proof
	if p.Height != post.H {
		return errors.New("frozen proof differs from Accepted height")
	}
	approved, ok := image.AcceptedRoute()
	if !ok {
		return errors.New("missing approved Settlement route")
	}
	if err := post.CheckID(approved, p.AcceptedID); err != nil {
		return err
	}
	if !bytes.Equal(post.RecordABI(), f.Record) {
		return errors.New("frozen record differs from AcceptedID")
	}
	opening := bridge.OutboxOpening{Account: p.OutboxAccount, Count: p.Tree.Count, Root: p.Tree.Root}
	return image.VerifyAcceptedRoot(post, f.Root, opening)
}

var conflictKey = []byte("native-conflict")

func Stop(db *pebble.DB, evidence string, cause error) error {
	err := fmt.Errorf("%s: %w", evidence, cause)
	return errors.Join(err, db.Set(conflictKey, []byte(err.Error()), pebble.Sync))
}

func CheckConflict(db *pebble.DB) error {
	detail, closer, err := db.Get(conflictKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()
	return fmt.Errorf("%w: %s", l1source.ErrFinalityConflict, detail)
}
