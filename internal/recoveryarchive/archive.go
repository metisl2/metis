// Package recoveryarchive independently restores finalized history from one archive mount.
package recoveryarchive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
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

// VerifyPair isolates the two restores, including their finality evidence,
// Blobs and any native material needed by older ranges. Only an authenticated
// conflict is handed to the owner of the installed node during verification.
func VerifyPair(ctx context.Context, image *genesis.Image, route string, pair []da.RecoveryArchive, target protocol.FinalizedRange, local *node.History, halt func(node.RecoveryConflict) error) (node.RecoveredHistory, error) {
	return verifyPair(ctx, image, route, pair, target, local, halt, nil)
}

type inspectArchive func(string, *node.History) error

func verifyPair(ctx context.Context, image *genesis.Image, route string, pair []da.RecoveryArchive, target protocol.FinalizedRange, local *node.History, halt func(node.RecoveryConflict) error, inspect inspectArchive) (node.RecoveredHistory, error) {
	var first recovered
	coverage, err := da.VerifyRecoveryPair(pair, target, func(archive da.RecoveryArchive) (da.ArchiveRecovery, error) {
		result, err := restore(ctx, image, route, archive, target, local, halt, inspect)
		if err != nil {
			return da.ArchiveRecovery{}, err
		}
		if first.Manifests == nil {
			first = result
		} else if (first.evidence == nil) != (result.evidence == nil) ||
			(first.native == nil) != (result.native == nil) || first.proofConfig != result.proofConfig || first.evidence != nil && first.evidence.Route() != result.evidence.Route() ||
			!maps.EqualFunc(first.anchors, result.anchors, bytes.Equal) {
			return da.ArchiveRecovery{}, errors.New("independent archives disagree on recovery authorization or Anchor inputs")
		}
		return result.ArchiveRecovery, nil
	})
	if err != nil {
		return node.RecoveredHistory{}, err
	}
	return node.RecoveredHistory{Coverage: coverage, Evidence: first.evidence, Native: first.native, Anchors: first.anchors}, nil
}

type recovered struct {
	da.ArchiveRecovery
	proofConfig common.Hash
	evidence    *publication.Evidence
	native      *publication.Settlement
	anchors     map[common.Hash][]byte
}

// restore authenticates the publication history and restores its full prefix
// from one archive. Compare the target before discarding the workspace.
func restore(ctx context.Context, image *genesis.Image, route string, archive da.RecoveryArchive, target protocol.FinalizedRange, local *node.History, halt func(node.RecoveryConflict) error, inspect inspectArchive) (_ recovered, err error) {
	root := archive.Root
	var empty recovered
	dirName := filepath.Join(root, "finality", target.ID.Hex())
	if _, err := os.Stat(dirName); errors.Is(err, os.ErrNotExist) {
		dirName = filepath.Join(root, "finality")
	}
	settlements, err := publication.VerifyFinalized(ctx, image, route, dirName, target.Head.H, target.ID, publication.FinalizedPrefix)
	if err != nil {
		return empty, err
	}
	dir, err := os.MkdirTemp("", "metis-archive-recovery-*")
	if err != nil {
		return empty, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	workspace, err := node.OpenArchiveRecovery(ctx, dir, image, halt)
	if err != nil {
		return empty, err
	}
	defer func() { err = errors.Join(err, workspace.Close()) }()
	var result recovered
	for _, s := range settlements {
		result.evidence, err = RestoreSettlement(ctx, image, root, workspace, s)
		if err != nil {
			return empty, settled.HaltOnFinalizedConflict(workspace, s, err)
		}
	}
	last := settlements[len(settlements)-1]
	head := workspace.Head()
	if last.AcceptedID != target.ID || head.BlockAnchor() != target.Head || last.Accepted.BatchCommitment != target.BatchCommitment || target.Outbox == nil || last.Accepted.Outbox != *target.Outbox {
		return empty, errors.New("archive recovered a different Accepted endpoint")
	}
	missing, err := workspace.History().MissingReplayPublicKeys()
	if err != nil || len(missing) > 0 {
		return empty, errors.Join(err, errors.New("incomplete recovered public keys"))
	}
	result.proofConfig = last.Accepted.ProofConfigHash
	// Native History and the penalty approval are independent. Even when
	// History cannot be substituted, a proven penalty can depend on policy.
	proof, err := last.FinalizedEvidence()
	if err != nil || proof == nil {
		return empty, errors.Join(err, errors.New("missing finalized recovery evidence"))
	}
	result.CheckPolicy = proof.CheckPolicy
	// Complete native proofs can restore signatures under an unknown
	// historical program. A later approval cannot advance History past it.
	if !publication.KnownHistoryPrograms(settlements) {
		result.evidence = nil
	} else if last.NativeOnly() {
		result.native = &last
	}
	for _, b := range last.Batches {
		result.Manifests = append(result.Manifests, b.Manifest)
	}
	result.anchors, err = local.CompareRecovered(ctx, workspace.History(), result.Manifests)
	if err != nil {
		return empty, err
	}
	if inspect != nil {
		if err := inspect(archive.FailureDomain, workspace.History()); err != nil {
			return empty, err
		}
	}
	return result, nil
}

// RestoreSettlement replays the Batches of one settlement, in order, against a
// publication authenticated by the caller, and checks the endpoint they reach.
func RestoreSettlement(ctx context.Context, image *genesis.Image, root string, workspace *node.Node, s publication.Settlement) (*publication.Evidence, error) {
	// A mounted archive is an independent source. Never fill a missing
	// object from a different mount or an already installed overlap.
	if len(s.Batches) > 0 && s.Batches[0].Manifest.StartHeight != workspace.Head().H+1 {
		return nil, errors.New("archive does not extend the isolated workspace")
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
			return nil, &settled.Gap{Height: m.StartHeight, BatchID: b.BatchID, Cause: err}
		}
	}
	read := func(b publication.Batch, i int) (da.MatchedBlob, error) {
		data, err := readArchiveObject(filepath.Join(root, dastore.BlobKey(b.Manifest.NetworkInstanceID, b.BatchID, i)), len(kzg4844.Blob{}))
		if err != nil {
			return da.MatchedBlob{}, err
		}
		return da.MatchBlob(data, b.BlobVersionedHashes[i])
	}
	evidence, err := s.Recovery()
	if err != nil {
		return nil, err
	}
	history := ""
	if evidence == nil {
		history = filepath.Join(root, "history")
	}
	var native string
	if s.Finalized() {
		native = filepath.Join(root, "native")
	}
	_, gap := settled.Restore(ctx, image, workspace, history, native, s, evidence, read)
	if gap != nil {
		return nil, gap
	}
	return evidence, nil
}
