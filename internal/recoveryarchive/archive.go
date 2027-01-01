// Package recoveryarchive independently restores finalized history from one archive mount.
package recoveryarchive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay/settled"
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
func Verify(ctx context.Context, image *genesis.Image, route, root string, target protocol.FinalizedRange, live *node.Node) (_ da.SettledManifests, err error) {
	var empty da.SettledManifests
	dirName := filepath.Join(root, "finality", target.ID.Hex())
	if _, err := os.Stat(dirName); errors.Is(err, os.ErrNotExist) {
		dirName = filepath.Join(root, "finality")
	}
	history, err := publication.VerifyFinalizedHistory(ctx, image, route, dirName)
	if err != nil {
		return empty, err
	}
	// Compare every authenticated L1 record, independently of the
	// availability of the mount's DA objects.
	if _, err := live.CheckRecoveryEndpoints(history); err != nil {
		return empty, err
	}
	settlements, err := publication.SelectFinalized(history, target.Head.H, target.ID, publication.FinalizedPrefix)
	if err != nil {
		return empty, err
	}
	if target.Head.H > live.History().Head().H {
		return empty, errors.New("archive target is not installed")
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
			return empty, live.ConfirmRecoveryFailure(err)
		}
	}
	last := settlements[len(settlements)-1]
	head := workspace.Head()
	if last.AcceptedID != target.ID || head.BlockAnchor() != target.Head ||
		last.Accepted.ProofConfigHash != target.ProofConfigHash || last.Accepted.BatchCommitment != target.BatchCommitment ||
		target.Outbox == nil || last.Accepted.Outbox != *target.Outbox {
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
func RestoreSettlement(ctx context.Context, image *genesis.Image, root string, workspace *node.Node, s publication.Settlement) error {
	// A mounted archive is an independent source. Never fill a missing
	// object from a different mount or an already installed overlap.
	if len(s.Batches) > 0 && s.Batches[0].Manifest.StartHeight != workspace.Head().H+1 {
		return errors.New("archive does not extend the isolated workspace")
	}
	for _, b := range s.Batches {
		m := b.Manifest
		raw, err := readArchiveObject(filepath.Join(root, dastore.ManifestKey(m.NetworkInstanceID, b.BatchID)), da.ManifestABIBytes)
		if err == nil {
			var expected []byte
			expected, err = m.ABIEncode()
			if err == nil && !bytes.Equal(expected, raw) {
				err = errors.New("archived manifest differs from publication")
			}
		}
		if err != nil {
			return &settled.Gap{Height: m.StartHeight, BatchID: b.BatchID, Cause: err}
		}
	}
	read := func(b publication.Batch, i int) (da.MatchedBlob, error) {
		data, err := readArchiveObject(filepath.Join(root, dastore.BlobKey(b.Manifest.NetworkInstanceID, b.BatchID, i)), len(kzg4844.Blob{}))
		if err != nil {
			return da.MatchedBlob{}, err
		}
		return da.MatchBlob(data, b.BlobVersionedHashes[i])
	}
	_, gap := settled.Restore(ctx, image, workspace, filepath.Join(root, "history"), s, read)
	if gap != nil {
		return gap
	}
	return nil
}
