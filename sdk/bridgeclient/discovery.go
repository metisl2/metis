package bridgeclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/protocol/bridge"
)

// DiscoverRange tries permanent and live references, alternate evidence for
// those roots and other roots covering the interval. usable checks
// the target chain's cache or current certification route. The caller limits
// the number of pages and aggregate Envelope bytes across candidates.
func DiscoverRange(ctx context.Context, client *http.Client, origin *url.URL, d bridge.SourceDomain, tree common.Hash, epoch, nonce, width uint64, budget int64, pages int, usable func(context.Context, common.Hash, Proof) error) (common.Hash, Proof, error) {
	var zero common.Hash
	if pages <= 0 || usable == nil {
		return zero, Proof{}, errors.New("missing discovery budget or target route verifier")
	}
	seen := map[common.Hash]bool{}
	uncovered := map[common.Hash]bool{}
	// Every candidate covers the same source positions. Recheck membership
	// under each root without charging the Envelope bytes more than once.
	var envelopes []hexutil.Bytes
	var last error
	for ref, expectedRoot := range discoveryCandidates(ctx, client, origin, tree, epoch, pages, uncovered) {
		if ref == zero || seen[ref] {
			continue
		}
		if budget <= 0 && uint64(len(envelopes)) < width {
			last = errEnvelopeBudget
			break
		}
		p, err := readRoot(ctx, client, origin, d, ref, expectedRoot, nonce, width)
		if errors.Is(err, errCatalogRoot) {
			// A misplaced entry can still appear in the correct epoch catalog.
			continue
		}
		if err != nil {
			if errors.Is(err, errRootCoverage) {
				uncovered[expectedRoot] = true
			}
			last = err
			seen[ref] = true
			continue
		}
		seen[ref] = true
		if p.Identity.Epoch != epoch || imt.TreeID(p.Identity) != tree {
			uncovered[expectedRoot] = true
			last = errors.New("unexpected discovery tree")
			continue
		}
		p.Envelopes = envelopes
		p, err = openEnvelopes(ctx, client, origin, d, p, nonce, width, &budget)
		envelopes = p.Envelopes
		if err == nil {
			err = usable(ctx, ref, p)
		}
		if err == nil {
			return ref, p, nil
		}
		last = err
	}
	if err := ctx.Err(); err != nil {
		return zero, Proof{}, err
	}
	return zero, Proof{}, errors.Join(errors.New("no usable published root within discovery budget"), last)
}

func discoveryCandidates(ctx context.Context, client *http.Client, origin *url.URL, tree common.Hash, epoch uint64, pages int, uncovered map[common.Hash]bool) iter.Seq2[common.Hash, common.Hash] {
	return func(yield func(common.Hash, common.Hash) bool) {
		var zero common.Hash
		dir := fmt.Sprintf("v1/trees/%s/epochs/%d", tree, epoch)
		var roots []common.Hash
		for _, file := range []string{"latest.json", "live.json"} {
			var preferred struct{ RootRef, RootIdentity common.Hash }
			raw, err := readObject(ctx, client, origin, dir+"/"+file, catalogObjectLimit)
			if err == nil && json.Unmarshal(raw, &preferred) == nil && preferred.RootRef != zero && preferred.RootIdentity != zero {
				if !yield(preferred.RootRef, preferred.RootIdentity) {
					return
				}
				if !uncovered[preferred.RootIdentity] && !slices.Contains(roots, preferred.RootIdentity) {
					roots = append(roots, preferred.RootIdentity)
				}
			}
		}
		for _, root := range roots {
			for ref := range catalogRefs(ctx, client, origin, "v1/root-evidence/"+root.Hex(), &pages) {
				if !yield(ref, root) {
					return
				}
			}
		}
		for ref := range catalogRefs(ctx, client, origin, dir+"/roots", &pages) {
			if !yield(ref, zero) {
				return
			}
		}
	}
}

const catalogObjectLimit = 4096

// Read only digest-verified immutable pages. Failure in a catalog leaves the
// other discovery route available within the shared request budget.
func catalogRefs(ctx context.Context, client *http.Client, origin *url.URL, catalog string, pages *int) iter.Seq[common.Hash] {
	return func(yield func(common.Hash) bool) {
		if *pages == 0 {
			return
		}
		raw, err := readObject(ctx, client, origin, catalog+"/index.json", catalogObjectLimit)
		var head struct{ Page common.Hash }
		if err != nil || json.Unmarshal(raw, &head) != nil {
			return
		}
		for at := head.Page; at != (common.Hash{}) && *pages > 0; {
			*pages--
			raw, err = readObject(ctx, client, origin, catalog+"/pages/"+at.Hex()+".json", catalogObjectLimit)
			if err != nil || crypto.Keccak256Hash(raw) != at {
				return
			}
			var page struct{ RootRef, Previous common.Hash }
			if json.Unmarshal(raw, &page) != nil || !yield(page.RootRef) {
				return
			}
			at = page.Previous
		}
	}
}
