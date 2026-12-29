package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// RecoveredAnchors supplies missing inputs for one archive audit. Each
// preimage must still open its installed root, and cannot replace an UPDATE
// proof or override existing data.
type RecoveredAnchors map[common.Hash][]byte

// RecoveredHistory is a single maintenance attempt. Coverage alone can
// support signature retirement. History retirement also requires the evidence
// and a new local check of all bindings at commit time.
type RecoveredHistory struct {
	Coverage da.RecoveryCoverage
	Evidence *publication.Evidence
	Native   *publication.Settlement
	Anchors  RecoveredAnchors
}

// NativeOnly matches authenticated historical policy to the exact restored
// settlement. Unrecognized configurations cannot advance a retention cursor.
func (r RecoveredHistory) NativeOnly() bool {
	s := r.Native
	if s == nil || r.Evidence != nil || !s.NativeOnly() {
		return false
	}
	manifests, id, _ := r.Coverage.Settlement()
	if len(manifests) == 0 || id != s.AcceptedID || len(manifests) != len(s.Batches) {
		return false
	}
	for i, m := range manifests {
		if m != s.Batches[i].Manifest {
			return false
		}
	}
	return true
}

// CompareRecovered checks one isolated restore before its database is closed.
// Only genuinely missing preimages can be staged. A conflicting local copy is
// never overwritten, even when a second archive agrees with the first.
func (v *History) CompareRecovered(ctx context.Context, restored *History, manifests da.SettledManifests) (RecoveredAnchors, error) {
	if err := manifests.Check(); err != nil {
		return nil, err
	}
	if manifests.Last().EndHeight != restored.Head().H {
		return nil, errors.New("different recovery endpoint")
	}
	return v.compareRecovered(ctx, restored, manifests)
}

// ComparePrepared checks a competing partition across Accepted boundaries.
// The recovery verifier has already authenticated every original settlement.
func (v *History) ComparePrepared(ctx context.Context, restored *History, p da.Prepared) error {
	_, err := v.compareRecovered(ctx, restored, da.SettledManifests{p.Manifest})
	return err
}
func (v *History) compareRecovered(ctx context.Context, restored *History, manifests da.SettledManifests) (RecoveredAnchors, error) {
	network := v.image.NetworkInstanceID()
	if manifests.First().NetworkInstanceID != network || restored.image.NetworkInstanceID() != network {
		return nil, errors.New("different recovery network")
	}
	local, remote := v.readView(), restored.readView()
	start, end := manifests.First().StartHeight, manifests.Last().EndHeight
	if start <= local.HistoryBaseHeight() || end > local.Head().H || end > remote.Head().H {
		return nil, errors.New("recovery range outside installed history")
	}
	c := historyComparison{
		local: v, recovered: restored,
		missing: make(map[common.Hash][]byte), keys: make(map[protocol.Hash]bool),
	}
	parent, err := c.checkHead(start - 1)
	if err != nil {
		return nil, err
	}
	published, err := v.PublicationRoot(parent)
	if err != nil {
		return nil, err
	}
	if err := c.checkPublication(parent.H, published); err != nil {
		return nil, err
	}
	if err := c.checkAnchor(published); err != nil {
		return nil, err
	}
	for h := start; ; h++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		head, err := c.checkHead(h)
		if err != nil {
			return nil, err
		}
		published, err = c.checkReplay(parent, head, published)
		if err != nil {
			return nil, fmt.Errorf("recovered height %d: %w", h, err)
		}
		if h == end {
			return c.missing, nil
		}
		parent = head
	}
}

// The two views and the set of previously compared keys are scoped to one
// independent restore. The next archive starts with an empty set.
type historyComparison struct {
	local, recovered *History
	missing          map[common.Hash][]byte
	keys             map[protocol.Hash]bool
}

func (c *historyComparison) checkHead(h uint64) (protocol.Head, error) {
	head, err := c.recovered.Records().InstalledHeadAt(h)
	if err != nil {
		return head, err
	}
	box, err := c.recovered.InstalledOutbox(head)
	if err != nil {
		return head, err
	}
	actual, match, err := c.local.MatchAnchor(head.Anchor(box))
	if err != nil || match != AnchorMatched || actual != head {
		return head, errors.Join(err, fmt.Errorf("recovered Head or Outbox mismatch at H%d", h))
	}
	return head, nil
}

func (c *historyComparison) checkPublication(h uint64, want common.Hash) error {
	source, err := c.recovered.readView().InstalledPublication(h)
	if err != nil || source == nil || source.AnchorRoot != want {
		return errors.Join(err, fmt.Errorf("recovered publication mismatch at H%d", h))
	}
	return nil
}

func (c *historyComparison) checkAnchor(root common.Hash) error {
	v, restored := c.local, c.recovered
	raw, err := restored.image.ReadAnchorInput(restored.cl, root)
	if err != nil {
		return err
	}
	if _, err = restored.image.PublishedAnchor(raw, root); err != nil {
		return err
	}
	installed, err := v.image.ReadAnchorInput(v.cl, root)
	if err != nil {
		if ok, e := v.cl.Has(storage.SourceInputKey(root)); e != nil || ok {
			return errors.Join(err, e)
		}
		c.missing[root] = raw
		return nil
	}
	if !bytes.Equal(installed, raw) {
		return errors.New("archived Anchor differs from installed input")
	}
	return nil
}

func (c *historyComparison) checkKey(id protocol.Hash) error {
	if c.keys[id] {
		return nil
	}
	network := protocol.NetworkInstanceID(c.local.image.NetworkInstanceID())
	a, err := protocol.ResolveHistoricalKey(network, id, c.local.PublicKey)
	if err != nil {
		return err
	}
	b, err := protocol.ResolveHistoricalKey(network, id, c.recovered.PublicKey)
	if err != nil {
		return err
	}
	if !a.Equal(b) {
		return errors.New("recovered public key differs from installed key")
	}
	c.keys[id] = true
	return nil
}

func (c *historyComparison) checkReplay(parent, head protocol.Head, published common.Hash) (common.Hash, error) {
	h := head.H
	a, err := c.local.Records().InstalledReplay(h)
	if err != nil {
		return common.Hash{}, err
	}
	b, err := c.recovered.Records().InstalledReplay(h)
	if err != nil || !a.Public().Equal(b.Public()) || a.Public().Body().BuildContext().Parent != parent {
		return common.Hash{}, errors.Join(err, errors.New("recovered replay mismatch"))
	}
	obligations, err := a.Public().Obligations()
	if err != nil {
		return common.Hash{}, err
	}
	for _, role := range obligations.Roles() {
		if err := c.checkKey(role.KeyID); err != nil {
			return common.Hash{}, err
		}
	}
	update, next := a.Public().Publication(published)
	if update {
		if err := c.checkAnchor(a.Public().Body().BuildContext().PublicationPlan); err != nil {
			return common.Hash{}, fmt.Errorf("invalid UPDATE: %w", err)
		}
	}
	// Every NORMAL applies the entering Published root to EL. CL-only
	// heights keep both the execution state and the previous publication.
	if protocol.CommitResult(a.Public().Header().Kind) == protocol.Normal {
		for _, reveal := range obligations.Reveals() {
			if err := c.checkKey(reveal.Context.KeyID); err != nil {
				return common.Hash{}, err
			}
		}
		if err := c.local.compareRecoveredExecution(c.recovered, head, published); err != nil {
			return common.Hash{}, err
		}
	} else if head.E != parent.E || head.ExecutionHash != parent.ExecutionHash || head.ExecutionRoot != parent.ExecutionRoot {
		return common.Hash{}, errors.New("consensus-only result changed execution")
	}
	root, err := c.local.PublicationRoot(head)
	if err != nil || root != next {
		return common.Hash{}, errors.Join(err, errors.New("installed publication mismatch"))
	}
	return next, c.checkPublication(h, next)
}

func (v *History) compareRecoveredExecution(restored *History, head protocol.Head, applied common.Hash) error {
	hash := head.ExecutionHash
	header := v.GetHeader(hash, head.E)
	if header == nil || header.Root != head.ExecutionRoot || head.E <= v.image.Execution.Number {
		return errors.New("missing recovered execution header")
	}
	for _, view := range []*History{v, restored} {
		prev, err := view.readView().PublicationRoot(view.GetHeader(header.ParentHash, head.E-1))
		if err != nil || prev != applied {
			return errors.Join(err, errors.New("recovered Applied publication mismatch"))
		}
	}
	// The fee index exists only on blocks that charge transactions.
	if header.TxHash != types.EmptyTxsHash {
		local, err := storage.NewExecution(v.el, v.cl).BlockDAPrice(hash)
		if err != nil {
			return err
		}
		remote, err := storage.NewExecution(restored.el, restored.cl).BlockDAPrice(hash)
		if err != nil || local != remote {
			return errors.Join(err, errors.New("recovered DA price mismatch"))
		}
	}
	receipts := rawdb.ReadReceiptsRLP(restored.el, hash, head.E)
	if len(receipts) == 0 || !bytes.Equal(receipts, rawdb.ReadReceiptsRLP(v.el, hash, head.E)) {
		return errors.New("recovered receipts differ from installed receipts")
	}
	actual, err := v.cl.Get(storage.VaultFlowKey(hash))
	if err != nil {
		return err
	}
	expected, err := restored.cl.Get(storage.VaultFlowKey(hash))
	if err != nil || !bytes.Equal(actual, expected) {
		return errors.Join(err, errors.New("recovered vault fees differ from installed fees"))
	}
	return nil
}
