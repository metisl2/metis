package replay

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/l1source"
)

type BlobSources struct {
	NativeRecords string
	Archive       *dastore.Store
	Beacon        []l1source.Reference
}

func (sources BlobSources) reader(ctx context.Context, authority l1source.Authority) settled.BlobReader {
	return func(batch publication.Batch, i int) (da.MatchedBlob, error) {
		return sources.read(ctx, authority, batch, i)
	}
}

func (sources BlobSources) read(ctx context.Context, authority l1source.Authority, batch publication.Batch, i int) (da.MatchedBlob, error) {
	expected := batch.BlobVersionedHashes[i]
	var failures error
	if sources.Archive != nil {
		blob, err := sources.Archive.ReadBlob(ctx, batch.Manifest, batch.BatchID, i, expected)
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
			for _, source := range sources.Beacon {
				blob, err := readBeaconBlob(ctx, source, slot, location.Index, expected)
				if err == nil {
					return blob, nil
				}
				failures = errors.Join(failures, fmt.Errorf("reading Beacon slot %d: %w", slot, err))
			}
		}
	}
	message := fmt.Sprintf("batch %s Blob %d unavailable", batch.BatchID, i)
	if failures != nil {
		return da.MatchedBlob{}, fmt.Errorf("%s: %w", message, failures)
	}
	return da.MatchedBlob{}, errors.New(message)
}

// An authenticated Ethereum position identifies the candidate bytes. The
// expected commitment authenticates the response independently of the server.
func readBeaconBlob(ctx context.Context, source l1source.Reference, slot uint64, index int, expected common.Hash) (da.MatchedBlob, error) {
	blobs, err := source.Blobs(ctx, slot)
	if err != nil {
		return da.MatchedBlob{}, err
	}
	if index < 0 || index >= len(blobs) {
		return da.MatchedBlob{}, errors.New("missing Blob index in Beacon response")
	}
	return da.MatchBlob(blobs[index], expected)
}
