package publication

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/settlementview"
)

// Only the descriptor becomes reachable in the interval's commit. Pages run
// forward from deployment so extending a prefix reuses its completed pages.
type storedProof struct {
	Route             settlementview.Identity
	Index             Index
	Ancestors, Ranges []common.Hash
}

type ancestor struct {
	Header *types.Header
	Block  *publicationBlock `json:",omitempty"`
}

func pageKey(id common.Hash) []byte { return append([]byte("history-evidence-part/"), id[:]...) }

// Stage writes immutable, unreferenced content outside the coordinator. A
// cancelled attempt can leave pages for the next attempt, never a live proof.
func (e *Evidence) Stage(ctx context.Context, db ethdb.KeyValueStore) ([]byte, error) {
	if e == nil || e.image == nil {
		return nil, errors.New("missing verified publication")
	}
	p := e.proof
	d := storedProof{Route: p.Route, Index: p.Index}
	d.Index.Ranges = nil
	var err error
	d.Ancestors, err = writePages(ctx, db, uint64(len(p.Headers)), func(i uint64) ancestor {
		h := p.Route.FromBlock + i
		a := ancestor{Header: p.Headers[h]}
		if b, ok := p.Blocks[h]; ok {
			a.Block = &b
		}
		return a
	})
	if err != nil {
		return nil, err
	}
	d.Ranges, err = writePages(ctx, db, uint64(len(p.Index.Ranges)), func(i uint64) publicationRange { return p.Index.Ranges[i] })
	if err != nil {
		return nil, err
	}
	if err := db.SyncKeyValue(); err != nil {
		return nil, err
	}
	return json.Marshal(d)
}

// Keep a single JSON record intact even when one execution block exceeds
// the target page size. Never buffer an entire L1 prefix to serialize it.
func writePages[T any](ctx context.Context, db ethdb.KeyValueStore, count uint64, at func(uint64) T) ([]common.Hash, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	var pages []common.Hash
	for i := range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := enc.Encode(at(i)); err != nil {
			return nil, err
		}
		if buf.Len() < ethdb.IdealBatchSize && i+1 < count {
			continue
		}
		id := crypto.Keccak256Hash(buf.Bytes())
		key := pageKey(id)
		has, err := db.Has(key)
		if err != nil {
			return nil, err
		}
		if has {
			raw, err := db.Get(key)
			if err != nil || !bytes.Equal(raw, buf.Bytes()) {
				return nil, errors.Join(err, errors.New("damaged publication evidence page"))
			}
		} else if err := db.Put(key, buf.Bytes()); err != nil {
			return nil, err
		}
		pages = append(pages, id)
		buf.Reset()
	}
	return pages, nil
}

// Reopen reconstructs untrusted input. A matching content address never
// substitutes for checking finality, publication events or local approvals.
func Reopen(ctx context.Context, image *genesis.Image, db ethdb.KeyValueReader, raw []byte, target common.Hash) (*Evidence, error) {
	var d storedProof
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	if d.Index.AcceptedID != target || len(d.Index.Ranges) != 0 || len(d.Ancestors) == 0 || len(d.Ranges) == 0 {
		return nil, errors.New("invalid recovery finality reference")
	}
	p := publicationProof{Route: d.Route, Index: d.Index, Headers: make(map[uint64]*types.Header), Blocks: make(map[uint64]publicationBlock)}
	if err := readPages(ctx, db, d.Ancestors, func(a ancestor) error {
		h := d.Route.FromBlock + uint64(len(p.Headers))
		if a.Header == nil || a.Header.Number == nil || !a.Header.Number.IsUint64() || a.Header.Number.Uint64() != h {
			return errors.New("out of order publication ancestor")
		}
		p.Headers[h] = a.Header
		if a.Block != nil {
			p.Blocks[h] = *a.Block
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := readPages(ctx, db, d.Ranges, func(r publicationRange) error {
		p.Index.Ranges = append(p.Index.Ranges, r)
		return nil
	}); err != nil {
		return nil, err
	}
	return p.reopen(ctx, image)
}

func readPages[T any](ctx context.Context, db ethdb.KeyValueReader, pages []common.Hash, add func(T) error) error {
	for _, id := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := db.Get(pageKey(id))
		if err != nil {
			return err
		}
		if crypto.Keccak256Hash(raw) != id {
			return errors.New("publication evidence page checksum mismatch")
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		for {
			var item T
			if err := dec.Decode(&item); err == io.EOF {
				break
			} else if err != nil {
				return err
			}
			if err := add(item); err != nil {
				return err
			}
		}
	}
	return nil
}
