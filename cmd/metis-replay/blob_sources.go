package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/l1sync"
	"github.com/metisl2/metis/l1source"
)

type replayBlobSources struct {
	archives dastore.Archives
	beacon   []l1source.Reference
}

func (sources replayBlobSources) read(ctx context.Context, authority l1source.Authority, batch l1sync.BatchPublication, i int) (kzg4844.Blob, error) {
	expected := batch.BlobVersionedHashes[i]
	var failures error
	if len(sources.archives) != 0 {
		blob, err := sources.archives.ReadBlob(ctx, batch.Manifest, batch.Accepted.BatchID, i, expected)
		if err == nil {
			return blob, nil
		}
		failures = err
	}
	if i < len(batch.BeaconBlobs) {
		for _, location := range batch.BeaconBlobs[i] {
			// The position and time come from the authenticated execution
			// block. The KZG hash still authenticates every downloaded Blob.
			if location.Timestamp < authority.BeaconGenesis.Time || authority.SlotSeconds == 0 {
				continue
			}
			elapsed := location.Timestamp - authority.BeaconGenesis.Time
			if elapsed%authority.SlotSeconds != 0 {
				continue
			}
			slot := elapsed / authority.SlotSeconds
			for _, source := range sources.beacon {
				blob, err := readBeaconBlob(ctx, source, slot, location.Index, expected)
				if err == nil {
					return blob, nil
				}
				failures = errors.Join(failures, fmt.Errorf("reading Beacon slot %d: %w", slot, err))
			}
		}
	}
	message := fmt.Sprintf("batch %s Blob %d unavailable", batch.Accepted.BatchID, i)
	if failures != nil {
		return kzg4844.Blob{}, fmt.Errorf("%s: %w", message, failures)
	}
	return kzg4844.Blob{}, errors.New(message)
}

// An authenticated Ethereum position identifies the candidate bytes. The
// expected commitment authenticates the response independently of the server.
func readBeaconBlob(ctx context.Context, source l1source.Reference, slot uint64, index int, expected common.Hash) (kzg4844.Blob, error) {
	blobs, err := source.Blobs(ctx, slot)
	if err != nil {
		return kzg4844.Blob{}, err
	}
	if index >= len(blobs) {
		return kzg4844.Blob{}, errors.New("missing Blob index in Beacon response")
	}
	return dastore.DecodeBlob(blobs[index], expected)
}
