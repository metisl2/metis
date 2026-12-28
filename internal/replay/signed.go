package replay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Signed advances the durable head one authenticated height at a time.
func Signed(ctx context.Context, image *genesis.Image, dir, records, history string, through uint64, resume bool, expected *protocol.Head) (_ protocol.Head, err error) {
	lock, err := lockDestination(dir)
	if err != nil {
		return protocol.Head{}, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	disk, err := os.OpenRoot(records)
	if err != nil {
		return protocol.Head{}, err
	}
	defer func() { _ = disk.Close() }()
	if err := checkConflict(dir); err != nil {
		return protocol.Head{}, err
	}
	_, err = os.Lstat(filepath.Join(dir, "genesis"))
	if errors.Is(err, os.ErrNotExist) {
		// Publish the approved Genesis before replay so each subsequent commit
		// is durable and a normal startup can adopt the recovery directory.
		stage := replayWorkspace{target: filepath.Join(dir, "genesis")}
		if err = stage.open(ctx, dir, image, ""); err == nil {
			err = stage.publish(ctx)
		}
		if err = errors.Join(err, stage.close()); err != nil {
			return protocol.Head{}, err
		}
	} else if err != nil {
		return protocol.Head{}, err
	} else if !resume {
		return protocol.Head{}, errors.New("replay destination already exists; use --resume")
	}
	n, err := node.OpenNodeContext(ctx, dir, image)
	if err != nil {
		return protocol.Head{}, err
	}
	defer func() { err = errors.Join(err, n.Close()) }()
	if n.Halted() {
		return protocol.Head{}, consensus.ErrSafetyHalt
	}
	if through < n.Head().H {
		return protocol.Head{}, errors.New("selected height precedes installed head")
	}
	supplement := history
	if supplement == "" {
		supplement = records
	}
	if err := checkSignedPrefix(ctx, n, disk, supplement); err != nil {
		return protocol.Head{}, err
	}
	if err := n.ReplayArchive(ctx, through, nil, func(h uint64) (storage.ReplayBundle, error) {
		if err := ctx.Err(); err != nil {
			return storage.ReplayBundle{}, err
		}
		return storage.ReadReplayBundleWithHistory(disk, h, history)
	}, nil); err != nil {
		return protocol.Head{}, err
	}
	head := n.Head()
	if expected != nil && *expected != head {
		return protocol.Head{}, errors.New("replay differs from selected final head")
	}
	return head, nil
}

// Reopen the original signed prefix, including all overlaps after the import
// base. State rotation does not move this boundary.
func checkSignedPrefix(ctx context.Context, n *node.Node, disk *os.Root, history string) error {
	for h := n.Records().HistoryBaseHeight(); h < n.Head().H; {
		h++
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := disk.ReadFile(fmt.Sprintf("%d.ssz", h))
		if err != nil {
			return err
		}
		record, err := protocol.DecodeRecord(raw)
		if err != nil {
			return err
		}
		if record.Header.Height != h {
			return fmt.Errorf("archive returned height %d for %d", record.Header.Height, h)
		}
		input, err := record.ReplayInputs()
		if err != nil {
			return err
		}
		if err := importSignedReplay(ctx, n, history, disk, raw, &input); err != nil {
			return fmt.Errorf("installed prefix at height %d: %w", h, err)
		}
	}
	return nil
}
