// One resumable large Witness is staged per node. A pull resumes at the last durable
// verified chunk and a publication resumes at a segment boundary.
package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/storage"
)

const DefaultReplayWitnessBytes = 128 << 20
const ArchiveReplayWitnessBytes = 256 << 20

// A page prefix has passed its chunk checks, but the complete Witness
// has not yet been authenticated. Keep retries on different routes separate.
type witnessRoute uint8

const (
	directWitness witnessRoute = iota
	primaryRelay
	alternateRelay
)

type witnessStage struct {
	mu          sync.Mutex
	dir         string
	replayBytes uint64
	temporary   bool
}

// ConfigureWitnessStore sets the local staging path and replay memory admission.
// Zero selects the node's full-node replay budget.
func (h *Host) ConfigureWitnessStore(dir string, replayBytes uint64) {
	h.witnesses.dir = dir
	h.witnesses.replayBytes = replayBytes
}

type witnessFile struct {
	*os.File
	index  storage.WitnessIndex
	offset uint64
}

func (s *witnessStage) open(index storage.WitnessIndex, source peer.ID, route witnessRoute) (*witnessFile, error) {
	limit := s.replayBytes
	if limit == 0 {
		limit = DefaultReplayWitnessBytes
	}
	if index.Length <= storage.WitnessSegmentBytes || index.Length > limit || index.Length > math.MaxInt {
		return nil, fmt.Errorf("witness length %d outside local replay budget %d", index.Length, limit)
	}
	if s.dir == "" {
		dir, err := os.MkdirTemp("", "metis-witness-")
		if err != nil {
			return nil, err
		}
		s.dir, s.temporary = dir, true
	}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, err
	}
	// Resuming against a different peer must still prove that peer serves every chunk.
	name := fmt.Sprintf("%x-%d-%s-%d.part", index.Hash[:], index.Length, source, route)
	if err := s.retain(name); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, name), os.O_CREATE|os.O_RDWR, 0600) // #nosec G304 -- name derived from hash, size and encoded PeerID.
	if err != nil {
		return nil, err
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	offset := uint64(size) // #nosec G115 -- successful SeekEnd is nonnegative.
	if offset > index.Length {
		offset = 0
	}
	if offset < index.Length {
		offset -= offset % chunkBytes
	}
	if int64(offset) != size {
		if err = f.Truncate(int64(offset)); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return &witnessFile{f, index, offset}, nil
}

func (s *witnessStage) retain(name string) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != name && filepath.Ext(entry.Name()) == ".part" {
			if err := os.Remove(filepath.Join(s.dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *witnessFile) pullPage(ctx context.Context, h *Host, id peer.ID, height, part uint64, m HistoryManifest, call historyCall) error {
	if err := m.validate(witnessSegmentType); err != nil {
		return err
	}
	start := (part - 1) * storage.WitnessSegmentBytes
	fileStart := int64(start)           // #nosec G115 -- stage offset is bounded by MaxInt.
	pageSize := int64(m.Content.Length) // #nosec G115 -- validated segment size.
	for pos := (f.offset - start) / chunkBytes; pos < uint64(len(m.Chunks)); pos++ {
		chunk, err := h.fetchChunk(ctx, id, height, part, pos, m, call)
		if err != nil {
			return err
		}
		if err = f.append(chunk); err != nil {
			return err
		}
	}
	hash := contentHasher(h.instance, witnessSegmentType, bundleSSZ)
	if _, err := io.CopyN(hash, io.NewSectionReader(f, fileStart, pageSize), pageSize); err != nil {
		return err
	}
	if common.BytesToHash(hash.Sum(nil)) != m.Content.Hash {
		if err := f.Truncate(fileStart); err != nil {
			return err
		}
		return fmt.Errorf("%w: reassembled witness segment differs from manifest", ErrInvalidBundle)
	}
	return nil
}
func (f *witnessFile) append(data []byte) error {
	offset := int64(f.offset) // #nosec G115 -- the stage enforces the addressable replay budget.
	_, err := f.WriteAt(data, offset)
	if err != nil {
		_ = f.Truncate(offset)
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Truncate(offset)
		return err
	}
	f.offset += uint64(len(data))
	return nil
}
func (f *witnessFile) complete() ([]byte, error) {
	if f.offset != f.index.Length {
		return nil, errors.New("incomplete witness")
	}
	// Allocate only after receiving the actual bytes within the configured replay budget.
	raw := make([]byte, int(f.offset)) // #nosec G115 -- checked in open.
	if _, err := f.ReadAt(raw, 0); err != nil {
		return nil, err
	}
	if crypto.Keccak256Hash(raw) != f.index.Hash {
		if err := f.Truncate(0); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: reassembled witness differs from archive commitment", ErrInvalidBundle)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		return nil, err
	}
	return raw, nil
}
