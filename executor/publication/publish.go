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
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol/bridge"
)

func tag(name string) common.Hash { return crypto.Keccak256Hash([]byte("METIS_" + name + "_V1")) }
func tagged(name string, data []byte) common.Hash {
	d := tag(name)
	return crypto.Keccak256Hash(d[:], crypto.Keccak256(data))
}

// Publisher binds the installed history to one store and its durable ledger.
type Publisher struct {
	Index  *indexer.Index
	Ledger *pebble.DB
	Store  Store
	Image  *genesis.Image
}

func (p Publisher) prepareArchive(work string, t Task) (*preparedUpload, error) {
	return p.prepare(t, func(f frozenEvidence) error { return f.verifyArchive(work, p.Image) })
}

// PublishPermanent checks a one-shot request before it can become a durable
// obligation. Once an upload may have started, resume only its frozen inputs.
func (p Publisher) PublishPermanent(ctx context.Context, work string, t Task) error {
	prior, pending, err := taskValue[Task](p.Ledger, jobKey(t))
	if err != nil {
		return err
	}
	if pending {
		if prior.Manifest != t.Manifest || prior.Height != t.Height {
			return errors.New("conflicting frozen publication")
		}
		t = prior
	}
	upload, err := p.prepareArchive(work, t)
	if err != nil {
		return err
	}
	return commitPublication(p.Ledger, t, func() error { return upload.publishArchive(ctx) })
}

// Both queued publication and rebuild already hold a durable task.
func (p Publisher) publishRetained(ctx context.Context, work string, t Task) error {
	upload, err := p.prepareArchive(work, t)
	if err != nil {
		return err
	}
	return upload.publishArchive(ctx)
}

func (u *preparedUpload) publishArchive(ctx context.Context) error {
	p := u.publisher
	if err := u.write(ctx, publicationCursor{ledger: p.Ledger}); err != nil {
		return err
	}
	return p.Store.discover(ctx, p.Ledger, u.manifest)
}

// RepairPermanent can use a backup stage, but cannot introduce a new root,
// consume a pending task or change either stream's upload cursor.
func (p Publisher) RepairPermanent(ctx context.Context, work string, t Task) error {
	done, ok, err := taskValue[Task](p.Ledger, completedKey(t))
	if err != nil {
		return err
	}
	if !ok || done.Height != t.Height || done.Manifest != t.Manifest {
		return errors.New("repair requires a matching completed publication")
	}
	upload, err := p.prepareArchive(work, t)
	if err != nil {
		return err
	}
	if err := upload.write(ctx, publicationCursor{}); err != nil {
		return err
	}
	for _, dir := range catalogDirs(t.Manifest) {
		if err := p.Store.repairCatalog(ctx, p.Ledger, dir, t.Manifest.RootRef); err != nil {
			return err
		}
	}
	return p.Store.discover(ctx, p.Ledger, t.Manifest)
}

func (p Publisher) freeze(t Task) (map[string][]byte, frozenEvidence, error) {
	s, err := p.Index.At(t.Height)
	if err != nil {
		return nil, frozenEvidence{}, err
	}
	return checkBundle(p.Index, s, t.Height, t.Stage, t.Manifest)
}

// Only a fully checked bundle can create an uncertain live write. Keep
// the checked bytes and the authority that selected them together.
type preparedUpload struct {
	publisher Publisher
	manifest  Manifest
	root      bridge.RootIdentity
	objects   map[string][]byte
	recheck   func() error
}

func (p Publisher) prepare(t Task, verify func(frozenEvidence) error) (*preparedUpload, error) {
	objects, frozen, err := p.freeze(t)
	if err != nil {
		return nil, err
	}
	check := func() error {
		if err := CheckConflict(p.Ledger); err != nil {
			return err
		}
		return verify(frozen)
	}
	if err := check(); err != nil {
		return nil, err
	}
	return &preparedUpload{p, t.Manifest, frozen.Root, objects, check}, nil
}

// Keep the reference private until its immutable dependencies are readable.
func (u *preparedUpload) write(ctx context.Context, cursor publicationCursor) error {
	write := func(key string, data []byte) error {
		return u.publisher.Store.immutable(ctx, key, data)
	}
	if err := publishEpoch(u.publisher.Index, u.root, u.manifest, cursor, write); err != nil {
		return err
	}
	refKey := fmt.Sprintf(rootRefObjectPath, u.manifest.RootRef)
	for key, data := range u.objects {
		if key == refKey {
			continue
		}
		if err := write(key, data); err != nil {
			return err
		}
	}
	if err := u.recheck(); err != nil {
		return err
	}
	return write(refKey, u.objects[refKey])
}

func checkBundle(index *indexer.Index, s indexer.Snapshot, height uint64, stage string, m Manifest) (map[string][]byte, frozenEvidence, error) {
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
		return nil, frozenEvidence{}, err
	}
	if len(ref) != 96 || tagged("ROOT_REF", ref) != m.RootRef || !bytes.Equal(ref, m.refBytes()) {
		return nil, frozenEvidence{}, errors.New("invalid staged RootRef")
	}
	root, err := read(fmt.Sprintf(rootObjectPath, id))
	if err != nil {
		return nil, frozenEvidence{}, err
	}
	d := tag("ROOT_IDENTITY")
	if len(root) != 288 || crypto.Keccak256Hash(d[:], root) != id {
		return nil, frozenEvidence{}, errors.New("invalid staged RootIdentity")
	}
	r := s.Root
	if common.Hash(root[:32]) != r.SourceDomain || m.Epoch != r.Epoch {
		r, _, err = index.EpochAt(common.Hash(root[:32]), m.Epoch, height)
		if err != nil {
			return nil, frozenEvidence{}, err
		}
	}
	rootID, err := r.ID()
	if err != nil {
		return nil, frozenEvidence{}, err
	}
	tree := imt.TreeID(r)
	if !s.Checkpoint.Present || m.Tree != tree || m.TileFormatVersion != imt.TileFormatV1 || m.Epoch != r.Epoch || m.Count != r.EpochCount || m.Count == 0 || id != rootID {
		return nil, frozenEvidence{}, errors.New("manifest differs from installed Outbox root")
	}
	evidence, err := read(fmt.Sprintf(evidenceObjectPath, id, m.Evidence))
	if err != nil {
		return nil, frozenEvidence{}, err
	}
	proof, err := bridge.DecodeRootProof(evidence)
	if err != nil || tagged("ROOT_EVIDENCE", evidence) != m.Evidence || proof.Height != height {
		return nil, frozenEvidence{}, errors.New("invalid staged evidence")
	}
	record, err := read(fmt.Sprintf(acceptedObjectPath, proof.AcceptedID))
	if err != nil {
		return nil, frozenEvidence{}, err
	}
	return objects, frozenEvidence{
		Snapshot: s, Root: r, Proof: proof,
		Record: record,
	}, nil
}

func publishEpoch(index *indexer.Index, r bridge.RootIdentity, m Manifest, cursor publicationCursor, write func(string, []byte) error) error {
	var err error
	space := imt.TileSpace{TileFormatVersion: m.TileFormatVersion, Tree: m.Tree, Epoch: m.Epoch}
	cursor.prefix += fmt.Sprintf("%d/%s/%d/", space.TileFormatVersion, m.Tree, m.Epoch)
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
		return publishTile(index, r, space, m.Count, t, cursor, write)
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
		if err = write(key, data); err != nil {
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
}

func (c publicationCursor) get(key string) (uint64, error) {
	if c.ledger == nil {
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
	if c.ledger == nil {
		return nil
	}
	return c.ledger.Set([]byte(c.prefix+key), binary.BigEndian.AppendUint64(nil, n), pebble.Sync)
}

func publishTile(index *indexer.Index, r bridge.RootIdentity, space imt.TileSpace, count uint64, t imt.Tile, cursor publicationCursor, write func(string, []byte) error) error {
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
	if err = write(key, raw); err != nil {
		return err
	}
	if t.Width == imt.TileCapacity {
		return cursor.set(fmt.Sprintf("level/%d", t.Level), t.Index+1)
	}
	return cursor.set(key, uint64(t.Width))
}
