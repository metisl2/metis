// Package recoveryarchive independently restores finalized history from one archive mount.
package recoveryarchive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func readArchiveObject(path string, size int) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- operator mount and canonical object key.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(size)+1))
	if err == nil && len(data) != size {
		return nil, errors.New("invalid archived object size")
	}
	return data, err
}

// Verify authenticates the publication history and restores its full prefix from root.
func Verify(ctx context.Context, image *genesis.Image, route, root string, target protocol.FinalizedRange) (_ da.SettledManifests, err error) {
	var empty da.SettledManifests
	dirName := filepath.Join(root, "finality", target.ID.Hex())
	if _, err := os.Stat(dirName); errors.Is(err, os.ErrNotExist) {
		dirName = filepath.Join(root, "finality")
	}
	settlements, err := l1sync.VerifyPublicationPrefix(ctx, image, route, dirName, target.Head.H, target.ID)
	if err != nil {
		return empty, err
	}
	dir, err := os.MkdirTemp("", "metis-archive-recovery-*")
	if err != nil {
		return empty, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err = image.Install(dir); err != nil {
		return empty, err
	}
	workspace, err := node.OpenNodeContext(ctx, dir, image)
	if err != nil {
		return empty, err
	}
	defer func() { err = errors.Join(err, workspace.Close()) }()
	for _, s := range settlements {
		if err := RestoreSettlement(ctx, image, root, workspace, s); err != nil {
			return empty, err
		}
	}
	last := settlements[len(settlements)-1]
	head := workspace.Head()
	want := target.Head
	if want.Time == 0 {
		// The L1 StateAnchor omits the consensus timestamp.
		want.Time = head.Time
	}
	if last.AcceptedID != target.ID || head != want || last.Accepted.BatchID != target.BatchID || target.Outbox == nil || last.Accepted.Outbox != *target.Outbox {
		return empty, errors.New("archive recovered a different Accepted endpoint")
	}
	missing, err := workspace.History().MissingReplayPublicKeys()
	if err != nil || len(missing) > 0 {
		return empty, errors.Join(err, errors.New("incomplete recovered public keys"))
	}
	// The caller ties the finalized range to the manifests of its settlement.
	settled := make(da.SettledManifests, 0, len(last.Batches))
	for _, b := range last.Batches {
		settled = append(settled, b.Manifest)
	}
	return settled, nil
}

// RestoreSettlement replays the Batches of one settlement, in order, against a
// publication authenticated by the caller, and checks the endpoint they reach.
func RestoreSettlement(ctx context.Context, image *genesis.Image, root string, workspace *node.Node, s l1sync.SettlementPublication) error {
	for _, b := range s.Batches {
		if err := restoreBatch(ctx, image, root, workspace, b); err != nil {
			return err
		}
	}
	head := workspace.Head()
	want := s.Accepted.Head
	want.Time = head.Time
	outbox, err := workspace.InstalledOutbox(head)
	if err != nil || head != want || outbox != s.Accepted.Outbox {
		return errors.Join(err, errors.New("recovered endpoint differs from Accepted"))
	}
	return nil
}

// restoreBatch replays one Batch, archived under its own ID.
func restoreBatch(ctx context.Context, image *genesis.Image, root string, workspace *node.Node, b l1sync.BatchPublication) error {
	m, id := b.Manifest, b.BatchID
	raw, err := readArchiveObject(filepath.Join(root, dastore.ManifestKey(m.NetworkInstanceID, id)), da.ManifestABIBytes)
	if err != nil {
		return err
	}
	expected, err := m.ABIEncode()
	if err != nil || !bytes.Equal(expected, raw) {
		return errors.Join(err, errors.New("archived manifest differs from publication"))
	}
	blobs := make([]kzg4844.Blob, len(b.BlobVersionedHashes))
	for i := range blobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := readArchiveObject(filepath.Join(root, dastore.BlobKey(m.NetworkInstanceID, id, i)), len(blobs[i]))
		if err != nil {
			return err
		}
		copy(blobs[i][:], raw)
	}
	records, keys, err := da.RecoverBatchWithKeys(m, blobs, b.BlobVersionedHashes, protocol.BlockIDDomain(image.ConsensusProfile().BlockDomain), image.ProfilesAt)
	if err != nil {
		return err
	}
	for id, key := range keys {
		if err := workspace.RetainPublicKey(protocol.KeyRecord{Algorithm: key.Algorithm, KeyID: id}, key.PublicKey); err != nil {
			return err
		}
	}
	for i := range records {
		r := &records[i]
		history, err := jsonfile.Read[l1source.History](filepath.Join(root, "history", fmt.Sprintf("%d.history.json", r.Header.Height)))
		if err == nil {
			if err := workspace.StageHistory(&history); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := workspace.ApplyAcceptedReplay(ctx, r); err != nil {
			return err
		}
	}
	return nil
}
