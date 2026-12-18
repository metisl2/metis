package executorrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

func (c proofConfig) routeWork() string {
	if c.EvidenceWork != "" {
		return c.EvidenceWork
	}
	return filepath.Dir(c.Network)
}

// The checkpoint is a witness for archival eligibility, not part of a RootRef.
func nativeRecord(work string, image *genesis.Image, id common.Hash) (checkpoint.VerifiedAccepted, error) {
	dir := filepath.Join(work, "accepted-finality")
	names, err := filepath.Glob(filepath.Join(dir, id.Hex()+".*.evidence.json"))
	if err != nil {
		return checkpoint.VerifiedAccepted{}, err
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
	return checkpoint.VerifiedAccepted{}, errors.Join(append(faults, fmt.Errorf("missing authenticated Accepted evidence for %s", id))...)
}

func frozenRoute(work string, image *genesis.Image) publication.RouteCheck {
	return func(ctx context.Context, f publication.FrozenEvidence) error {
		post, err := nativeRecord(work, image, f.Proof.AcceptedID)
		if err != nil {
			return err
		}
		if post.H != f.Snapshot.Head.H {
			return errors.New("staged height differs from verified Accepted")
		}
		if err = f.Snapshot.MatchFinalized(post); err != nil {
			return err
		}
		return verifyFrozen(image, post, f)
	}
}

func verifyFrozen(image *genesis.Image, post checkpoint.VerifiedAccepted, f publication.FrozenEvidence) error {
	p := f.Proof
	if p.Height != post.H {
		return errors.New("frozen proof differs from Accepted height")
	}
	approved, _ := image.AcceptedRoute()
	if err := post.CheckID(approved, p.AcceptedID); err != nil {
		return err
	}
	if !bytes.Equal(post.RecordABI(approved.SettlementProfile), f.Record) {
		return errors.New("frozen record differs from AcceptedID")
	}
	opening := bridge.OutboxOpening{Account: p.OutboxAccount, Count: p.Tree.Count, Root: p.Tree.Root}
	return image.VerifyAcceptedRoot(post, f.Root, opening)
}
