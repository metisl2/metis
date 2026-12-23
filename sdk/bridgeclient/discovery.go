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

// Keep the first selected RootRef with the opening or Dispatcher cache hit.
// Later ranges may discover different evidence for the same RootIdentity.
type rootAuthentication struct {
	ref     common.Hash
	opening bridge.RootProof
}

type selection struct {
	Proof
	auth rootAuthentication
}

// All candidates, ranges and mirrors charge the same request's budget.
func discoverRange(ctx context.Context, client *http.Client, origin *url.URL, d bridge.SourceDomain, tree common.Hash, epoch, nonce, width uint64, limits *Limits, open func(context.Context, common.Hash, Proof) (rootAuthentication, error)) (selection, error) {
	var zero common.Hash
	seen := map[common.Hash]bool{}
	uncovered := map[common.Hash]bool{}
	// Every candidate covers the same source positions. Recheck membership
	// under each root without charging the Envelope bytes more than once.
	var envelopes []hexutil.Bytes
	var last error
	for ref, expectedRoot := range discoveryCandidates(ctx, client, origin, tree, epoch, &limits.CatalogPages, uncovered) {
		if ref == zero || seen[ref] {
			continue
		}
		if limits.EnvelopeBytes <= 0 && uint64(len(envelopes)) < width {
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
		p, err = openEnvelopes(ctx, client, origin, d, p, nonce, width, &limits.EnvelopeBytes)
		envelopes = p.Envelopes
		if err == nil {
			var auth rootAuthentication
			auth, err = open(ctx, ref, p)
			if err == nil {
				return selection{Proof: p, auth: auth}, nil
			}
		}
		last = err
	}
	if err := ctx.Err(); err != nil {
		return selection{}, err
	}
	return selection{}, errors.Join(errors.New("no usable published root within discovery budget"), last)
}

func discoveryCandidates(ctx context.Context, client *http.Client, origin *url.URL, tree common.Hash, epoch uint64, pages *int, uncovered map[common.Hash]bool) iter.Seq2[common.Hash, common.Hash] {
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
			for ref := range catalogRefs(ctx, client, origin, "v1/root-evidence/"+root.Hex(), pages) {
				if !yield(ref, root) {
					return
				}
			}
		}
		for ref := range catalogRefs(ctx, client, origin, dir+"/roots", pages) {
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
