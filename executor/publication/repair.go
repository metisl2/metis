package publication

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Recover from missing discovery metadata after the caller has verified this
// root and all its dependencies. Mutable hint loss must not make a surviving
// private membership marker sufficient evidence of public discoverability.
func (s Store) repairCatalog(ctx context.Context, ledger *pebble.DB, dir string, ref common.Hash) error {
	return s.update(ctx, ledger, dir+"/index.json", func(raw []byte) ([]byte, error) {
		var head catalogHead
		edge := catalogPage{RootRef: ref}
		if raw != nil {
			if err := json.Unmarshal(raw, &head); err != nil {
				return nil, err
			}
			edge.Previous = &head.Page
		}
		for at := edge.Previous; at != nil; {
			page, err := s.recoverPage(ctx, ledger, dir, *at)
			if err != nil {
				return nil, err
			}
			if page.RootRef == ref {
				return nil, nil
			}
			at = page.Previous
		}
		return s.writePage(ctx, ledger, dir, edge)
	})
}

func (s Store) recoverPage(ctx context.Context, ledger *pebble.DB, dir string, hash common.Hash) (catalogPage, error) {
	var page catalogPage
	key := dir + "/pages/" + hash.Hex() + ".json"
	data, _, err := s.read(ctx, key, metadataLimit)
	missing := code(err, "NoSuchKey", "NotFound")
	if missing {
		saved, closer, e := ledger.Get(pageKey(hash))
		if e != nil {
			return page, fmt.Errorf("missing retained catalog page %s: %w", hash, e)
		}
		defer func() { _ = closer.Close() }()
		data, err = saved, nil
	}
	if err != nil {
		return page, fmt.Errorf("recover catalog page %s: %w", hash, err)
	}
	if crypto.Keccak256Hash(data) != hash {
		return page, errors.New("catalog page digest mismatch")
	}
	if err = json.Unmarshal(data, &page); err != nil {
		return page, err
	}
	if missing {
		err = s.immutable(ctx, key, data)
	}
	return page, err
}
