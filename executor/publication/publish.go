package publication

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/protocol/bridge"
)

func tag(name string) common.Hash { return crypto.Keccak256Hash([]byte("METIS_" + name + "_V1")) }
func tagged(name string, data []byte) common.Hash {
	d := tag(name)
	return crypto.Keccak256Hash(d[:], crypto.Keccak256(data))
}
func word(n uint64) []byte { var b [32]byte; binary.BigEndian.PutUint64(b[24:], n); return b[:] }

// Publish uses a staging bundle from the verified Accepted-finality producer.
// Callers retain that bundle until both origins have discoverable references.
// The ledger is dedicated to this pair of stores and survives process restarts.
func Publish(ctx context.Context, index *indexer.Index, height uint64, stage string, m Manifest, ledger *pebble.DB, stores [2]Store, repair bool, check RouteCheck) error {
	mode := Archive
	if repair {
		mode = Repair
	}
	if err := Upload(ctx, index, height, stage, m, ledger, stores, mode, check); err != nil {
		return err
	}
	return discoverReplicas(ctx, stores, m, repair)
}

// UploadMode separates progress for immutable dependencies. Repair always
// reads back both replicas without advancing either publication stream.
type UploadMode uint8

const (
	Archive UploadMode = iota
	Live
	Repair
)

// Upload only exposes immutable dependencies. Discovery is a separate commit.
func Upload(ctx context.Context, index *indexer.Index, height uint64, stage string, m Manifest, ledger *pebble.DB, stores [2]Store, mode UploadMode, check RouteCheck) error {
	if check == nil {
		return errors.New("missing publication authority")
	}
	s, err := index.At(height)
	if err != nil {
		return err
	}
	objects, frozen, err := checkBundle(index, s, height, stage, m)
	if err != nil {
		return err
	}
	refKey := fmt.Sprintf(rootRefObjectPath, m.RootRef)
	ref := objects[refKey]
	delete(objects, refKey)
	if err := check(ctx, frozen); err != nil {
		return err
	}
	replicate := func(key string, data []byte) error {
		return replicateObject(ctx, stores, key, data)
	}
	if err := publishEpoch(index, frozen.Root, m, ledger, mode, replicate); err != nil {
		return err
	}
	for key, data := range objects {
		if err := replicate(key, data); err != nil {
			return err
		}
	}
	if err := check(ctx, frozen); err != nil {
		return err
	}
	return replicate(refKey, ref)
}

func replicateObject(ctx context.Context, stores [2]Store, key string, data []byte) error {
	for _, store := range stores {
		if err := store.Immutable(ctx, key, data); err != nil {
			return err
		}
	}
	return nil
}

func checkBundle(index *indexer.Index, s indexer.Snapshot, height uint64, stage string, m Manifest) (map[string][]byte, FrozenEvidence, error) {
	// Check the closed set of referenced staging objects before any public write.
	objects := make(map[string][]byte)
	read := func(key string) ([]byte, error) {
		data, err := os.ReadFile(filepath.Join(stage, key)) // #nosec G304 G703 -- all keys are derived from fixed-width hashes.
		if err == nil {
			objects[key] = data
		}
		return data, err
	}
	id := m.RootIdentity
	ref, err := read(fmt.Sprintf(rootRefObjectPath, m.RootRef))
	if err != nil {
		return nil, FrozenEvidence{}, err
	}
	if len(ref) != 96 || tagged("ROOT_REF", ref) != m.RootRef || !bytes.Equal(ref, m.refBytes()) {
		return nil, FrozenEvidence{}, errors.New("invalid staged RootRef")
	}
	root, err := read(fmt.Sprintf(rootObjectPath, id))
	if err != nil {
		return nil, FrozenEvidence{}, err
	}
	d := tag("ROOT_IDENTITY")
	if len(root) != 288 || crypto.Keccak256Hash(d[:], root) != id {
		return nil, FrozenEvidence{}, errors.New("invalid staged RootIdentity")
	}
	r := s.Root
	if common.Hash(root[:32]) != r.SourceDomain || m.Epoch != r.Epoch {
		r, _, err = index.EpochAt(common.Hash(root[:32]), m.Epoch, height)
		if err != nil {
			return nil, FrozenEvidence{}, err
		}
	}
	rootID, err := r.ID()
	if err != nil {
		return nil, FrozenEvidence{}, err
	}
	tree := imt.TreeID(r)
	if !s.Checkpoint.Present || m.Tree != tree || m.TileFormatVersion != imt.TileFormatV1 || m.Epoch != r.Epoch || m.Count != r.EpochCount || m.Count == 0 || id != rootID {
		return nil, FrozenEvidence{}, errors.New("manifest differs from installed Outbox root")
	}
	evidence, err := read(fmt.Sprintf(evidenceObjectPath, id, m.Evidence))
	if err != nil {
		return nil, FrozenEvidence{}, err
	}
	proof, err := bridge.DecodeRootProof(evidence)
	if err != nil || tagged("ROOT_EVIDENCE", evidence) != m.Evidence || proof.Height != height {
		return nil, FrozenEvidence{}, errors.New("invalid staged evidence")
	}
	if err := checkAccepted(s, proof.AcceptedID, read); err != nil {
		return nil, FrozenEvidence{}, err
	}
	return objects, FrozenEvidence{
		Snapshot: s, Root: r, Proof: proof,
		Record: objects[fmt.Sprintf(acceptedObjectPath, proof.AcceptedID)],
	}, nil
}

func publishEpoch(index *indexer.Index, r bridge.RootIdentity, m Manifest, ledger *pebble.DB, mode UploadMode, replicate func(string, []byte) error) error {
	var err error
	space := imt.TileSpace{TileFormatVersion: m.TileFormatVersion, Tree: m.Tree, Epoch: m.Epoch}
	prefix := fmt.Sprintf("%d/%s/%d/", space.TileFormatVersion, m.Tree, m.Epoch)
	if mode == Live {
		prefix = "live-upload/" + prefix
	}
	cursor := publicationCursor{ledger, prefix, mode == Repair}
	var full [imt.Depth / imt.TileHeight]uint64
	for i := range full {
		full[i], err = cursor.get(fmt.Sprintf("level/%d", i*imt.TileHeight))
		if err != nil {
			return err
		}
	}
	err = imt.WalkDelta(m.Count, full, func(t imt.Tile) (bool, error) {
		key, err := t.Path(space)
		if err != nil {
			return false, err
		}
		n, err := cursor.get(key)
		return n == uint64(t.Width), err
	}, func(t imt.Tile) error {
		return publishTile(index, r, space, m.Count, t, cursor, replicate)
	})
	if err != nil {
		return err
	}
	first, err := cursor.get("envelopes")
	if err != nil {
		return err
	}
	for i := first; i < m.Count; i++ {
		data, err := index.Envelope(r.SourceDomain, r.EpochStartNonce+i)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("v1/trees/%s/epochs/%d/messages/%d", m.Tree, m.Epoch, i)
		if err = replicate(key, data); err != nil {
			return err
		}
		if err = cursor.set("envelopes", i+1); err != nil {
			return err
		}
	}
	return nil
}

type publicationCursor struct {
	ledger *pebble.DB
	prefix string
	repair bool
}

func (c publicationCursor) get(key string) (uint64, error) {
	if c.repair {
		return 0, nil
	}
	b, closer, err := c.ledger.Get([]byte(c.prefix + key))
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = closer.Close() }()
	if len(b) != 8 {
		return 0, errors.New("invalid publication cursor")
	}
	return binary.BigEndian.Uint64(b), nil
}
func (c publicationCursor) set(key string, n uint64) error {
	// A historical repair must not move a newer publication cursor.
	if c.repair {
		return nil
	}
	return c.ledger.Set([]byte(c.prefix+key), binary.BigEndian.AppendUint64(nil, n), pebble.Sync)
}

func checkAccepted(s indexer.Snapshot, accepted common.Hash, read func(string) ([]byte, error)) error {
	record, err := read(fmt.Sprintf(acceptedObjectPath, accepted))
	if err != nil {
		return err
	}
	h := s.Head
	post := bytes.Join([][]byte{word(h.H), h.BlockID[:], h.ConsensusRoot[:], word(h.E), h.ExecutionHash[:], h.ExecutionRoot[:],
		word(1), s.Checkpoint.Identity[:], s.Checkpoint.Root[:], word(s.Checkpoint.Count)}, nil)
	if len(record) != 64+len(post) || !bytes.Equal(record[64:], post) {
		return errors.New("accepted post-anchor differs from indexed common head")
	}

	return nil
}

func publishTile(index *indexer.Index, r bridge.RootIdentity, space imt.TileSpace, count uint64, t imt.Tile, cursor publicationCursor, replicate func(string, []byte) error) error {
	key, err := t.Path(space)
	if err != nil {
		return err
	}
	raw, err := index.Tile(r.SourceDomain, space.Epoch, count, t.Level, t.Index)
	if err != nil {
		return err
	}
	if len(raw) != int(t.Width)*common.HashLength {
		return errors.New("indexed Tile width mismatch")
	}
	if err = replicate(key, raw); err != nil {
		return err
	}
	if t.Width == imt.TileCapacity {
		return cursor.set(fmt.Sprintf("level/%d", t.Level), t.Index+1)
	}
	return cursor.set(key, uint64(t.Width))
}

func discoverReplicas(ctx context.Context, stores [2]Store, m Manifest, repair bool) error {
	for i, store := range stores {
		if repair {
			for _, dir := range catalogDirs(m) {
				if err := store.repairCatalog(ctx, stores[1-i], dir, m.RootRef); err != nil {
					return err
				}
			}
		}
		if err := store.Discover(ctx, m); err != nil {
			return err
		}
	}
	return nil
}
