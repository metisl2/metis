package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const historyPruneKey = "history-prune-progress"

// Through covers consecutive full settlements, including retained native
// programs. Released and Bytes are cumulative physical proof values. Retained
// counts distinct proofs still held in the most recent check. Deferred contains
// one height per staged proof awaiting release of an active candidate.
type HistoryProgress struct {
	Through, Window, Released, Retained, Bytes uint64
	Genesis, AcceptedID, BatchCommitment       common.Hash
	Archives                                   [2]VerifiedArchive
	Domains                                    [2]string
	Preserved                                  bool
	Deferred                                   []uint64 `json:",omitempty"`
}

type HistoryArchiveReceipt struct {
	StartHeight, EndHeight, Window, Released, Retained, Bytes uint64
	AcceptedID, BatchCommitment                               common.Hash
	Archives                                                  [2]VerifiedArchive
	Domains                                                   [2]string
	Preserved                                                 bool
}

func historyReceiptKey(commitment common.Hash) []byte {
	return append([]byte("history-archive-coverage/"), commitment[:]...)
}

func (n *History) HistoryArchiveReceipt(commitment common.Hash) (*HistoryArchiveReceipt, error) {
	key := historyReceiptKey(commitment)
	if has, err := n.cl.Has(key); err != nil || !has {
		return nil, err
	}
	raw, err := n.cl.Get(key)
	if err != nil {
		return nil, err
	}
	var r HistoryArchiveReceipt
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if r.BatchCommitment != commitment || r.AcceptedID == (common.Hash{}) || r.StartHeight == 0 || r.StartHeight > r.EndHeight || r.Window == 0 {
		return nil, errors.New("invalid history archive receipt")
	}
	return &r, nil
}

func (n *History) HistoryProgress() (HistoryProgress, error) {
	key := []byte(historyPruneKey)
	p := HistoryProgress{Genesis: n.image.Commitments.GenesisBlockID}
	if has, err := n.cl.Has(key); err != nil || !has {
		return p, err
	}
	raw, err := n.cl.Get(key)
	if err != nil {
		return p, err
	}
	var stored HistoryProgress
	if err := json.Unmarshal(raw, &stored); err != nil {
		return p, err
	}
	if stored.Genesis != p.Genesis || stored.Through == 0 || stored.Through > n.head.H ||
		!slices.IsSorted(stored.Deferred) || len(stored.Deferred) != 0 && (stored.Deferred[0] == 0 || stored.Deferred[len(stored.Deferred)-1] > stored.Through) {
		return p, errors.New("invalid history maintenance progress")
	}
	receipt, err := n.HistoryArchiveReceipt(stored.BatchCommitment)
	if err != nil || receipt == nil || receipt.EndHeight != stored.Through || receipt.AcceptedID != stored.AcceptedID ||
		receipt.Window != stored.Window || receipt.Preserved != stored.Preserved || receipt.Domains != stored.Domains ||
		receipt.Released > stored.Released || receipt.Bytes > stored.Bytes || receipt.Retained != stored.Retained ||
		!reflect.DeepEqual(receipt.Archives, stored.Archives) {
		return p, errors.Join(err, errors.New("history maintenance progress differs from its receipt"))
	}
	return stored, nil
}

func (n *History) CompactHistoryWitness(start, end uint64) (int64, error) {
	return storage.MeasureCompaction(n.cl.Path(), func() error {
		return storage.CompactSourceHistory(n.cl, start, end)
	})
}

// A restored interval or a deferred candidate can already have a durable
// proof. Open each such target before taking the writer. At commit, compare
// the descriptor again and recheck historical policies through the selected ID.
type priorPublication struct {
	descriptor []byte
	proof      *publication.Evidence
}

type preparedHistory struct {
	descriptor []byte
	prior      map[common.Hash]priorPublication
}

func (p *preparedHistory) preparePrior(ctx context.Context, view *History, h uint64, replacement *publication.Evidence) error {
	key := recoveredHeightKey(h)
	if has, err := view.cl.Has(key); err != nil || !has {
		return err
	}
	ref, err := readRecoveredLink(view.cl, h)
	if err != nil {
		return err
	}
	target := ref.target
	if _, ok := p.prior[target]; ok {
		return nil
	}
	raw, err := view.cl.Get(recoveredRangeKey(target))
	if err != nil {
		return err
	}
	// Stage checked the bytes of every page of the replacement.
	proof := replacement
	if proof == nil || proof.Target() != target || !bytes.Equal(p.descriptor, raw) {
		proof, err = publication.Reopen(ctx, view.image, view.cl, raw, target)
		if err != nil {
			return err
		}
	}
	p.prior[target] = priorPublication{raw, proof}
	return nil
}

// PrepareHistoryPrune persists only immutable proof pages outside the writer.
// The returned commit runs with exports drained under the coordinator. It
// checks current duties, policy, endpoint and all local record bindings again.
func (n *Node) PrepareHistoryPrune(ctx context.Context, recovered RecoveredHistory, archives [2]VerifiedArchive, window uint64) (func() error, error) {
	view := n.History()
	progress, err := view.HistoryProgress()
	if err != nil {
		return nil, err
	}
	manifests, _, _ := recovered.Coverage.Settlement()
	if err := manifests.Check(); err != nil {
		return nil, err
	}
	prepared := preparedHistory{prior: make(map[common.Hash]priorPublication)}
	if recovered.Evidence != nil {
		proof, err := recovered.Evidence.ForImage(ctx, view.image)
		if err != nil {
			return nil, err
		}
		frozen := *proof
		recovered.Evidence = &frozen
		prepared.descriptor, err = frozen.Stage(ctx, view.cl)
		if err != nil {
			return nil, err
		}
		for _, h := range progress.Deferred {
			if err := prepared.preparePrior(ctx, view, h, &frozen); err != nil {
				return nil, err
			}
		}
	}
	// Every height of a recovered settlement must name the same target.
	if progress.Through != manifests.Last().EndHeight {
		if err := prepared.preparePrior(ctx, view, manifests.First().StartHeight, recovered.Evidence); err != nil {
			return nil, err
		}
	}
	return func() error {
		return n.pruneHistoryBatch(ctx, recovered, archives, window, prepared)
	}, nil
}

func (n *Node) pruneHistoryBatch(ctx context.Context, recovered RecoveredHistory, archives [2]VerifiedArchive, window uint64, prepared preparedHistory) error {
	p, err := n.HistoryProgress()
	if err != nil {
		return err
	}
	s, id, domains := recovered.Coverage.Settlement()
	receipt, err := n.historyTarget(s, id, domains, archives, p, window)
	if err != nil {
		return err
	}
	facts := n.settlement.facts()
	receipt.Preserved = recovered.NativeOnly()
	if receipt.Preserved {
		proof, err := recovered.Native.FinalizedEvidence()
		if err != nil {
			return err
		}
		if err := proof.CheckPolicy(id); err != nil {
			return err
		}
		route := checkpoint.AcceptedRoute{Network: facts.Network, Instance: facts.Instance, OutboxDomain: n.image.FrozenExecution().OutboxDomain}
		if err := recovered.Native.Accepted.CheckID(route, id); err != nil {
			return err
		}
	} else if recovered.Evidence == nil || recovered.Native != nil || recovered.Evidence.Route().Instance != facts.Instance || recovered.Evidence.Route().Network != facts.Network {
		return errors.New("unapproved history recovery program or settlement instance")
	}
	start := receipt.StartHeight
	if len(p.Deferred) != 0 {
		start = min(start, p.Deferred[0])
	}
	if err := n.checkHistoryDuties(start, receipt.EndHeight); err != nil {
		return err
	}
	rows := n.cl.NewBatch()
	defer rows.Close()
	if receipt.Preserved {
		j := finalizedJournal(s, n.image.Schedule)
		if err := n.fork().checkReplayBindings(j, &finalizedRangeEvidence{Manifests: s}); err != nil {
			return err
		}
	} else if err = n.stageRecoveredRange(ctx, rows, recovered.Evidence, id, prepared.descriptor, releaseNativeHistory); err != nil {
		return err
	}
	if err := stageFinalizedManifests(rows, receipt.BatchCommitment, s); err != nil {
		return err
	}
	work := n.fork()
	work.historyEvidence = recoveredRange{}
	work.priorPublications = prepared.prior
	uses, err := n.historyUses(ctx, work, rows, recovered.Anchors, p, receipt)
	if err != nil {
		return err
	}
	release, err := storage.ReleaseSourceHistory(ctx, n.cl, rows, uses, n.source.parentRoot, receipt.Preserved)
	if err != nil {
		return err
	}
	if err := n.recordHistoryRelease(rows, p, receipt, release); err != nil {
		return err
	}
	if n.afterSync != nil {
		n.afterSync("history-prune-staged")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := n.checkHistoryDuties(start, receipt.EndHeight); err != nil {
		return err
	}
	// Staging can outlast the approval used by either archive restore.
	if err := recovered.Coverage.CheckPolicy(); err != nil {
		return err
	}
	if err := rows.Write(); err != nil {
		n.markHalted()
		return err
	}
	if n.afterSync != nil {
		n.afterSync("history-prune-written")
	}
	if err := n.cl.SyncKeyValue(); err != nil {
		n.markHalted()
		return err
	}
	if n.afterSync != nil {
		n.afterSync("history-prune-synced")
	}
	return nil
}

func (n *Node) historyTarget(s da.SettledManifests, id common.Hash, domains [2]string, archives [2]VerifiedArchive, p HistoryProgress, window uint64) (HistoryArchiveReceipt, error) {
	var r HistoryArchiveReceipt
	if err := s.Check(); err != nil {
		return r, err
	}
	m := s.Span()
	first := n.Records().FirstRecord()
	if window == 0 || first == 0 || m.StartHeight < first || m.EndHeight > n.head.H || n.head.H-m.EndHeight < window ||
		m.NetworkInstanceID != n.image.NetworkInstanceID() || id == (common.Hash{}) || domains[0] == "" || domains[1] == "" || domains[0] == domains[1] {
		return r, errors.New("ineligible history pruning range")
	}
	commitment, err := s.ID()
	if err != nil {
		return r, err
	}
	audit := !p.Preserved && len(p.Deferred) != 0 && m.EndHeight == p.Through && id == p.AcceptedID && commitment == p.BatchCommitment
	if !audit && m.StartHeight-1 != max(p.Through, first-1) {
		return r, errors.New("nonconsecutive history pruning range")
	}
	facts := n.settlement.facts()
	if facts == nil || facts.Instance == (common.Hash{}) {
		return r, errors.New("missing local finalized settlement")
	}
	end, err := n.finalizedEndpoints(facts, s, commitment)
	if err != nil || end.ID != id {
		return r, errors.Join(err, errors.New("history range lacks matching finalized endpoints"))
	}
	head, match, err := n.MatchAnchor(protocol.StateAnchor{BlockAnchor: end.Head, Outbox: *end.Outbox})
	if err != nil || match != AnchorMatched {
		return r, errors.Join(err, errors.New("history replacement endpoint differs from installed state"))
	}
	if err := n.checkHistoryArchives(head, domains, archives); err != nil {
		return r, err
	}
	return HistoryArchiveReceipt{
		StartHeight: m.StartHeight, EndHeight: m.EndHeight, Window: window, AcceptedID: id, BatchCommitment: commitment, Archives: archives, Domains: domains,
	}, nil
}

func (n *Node) checkHistoryArchives(head protocol.Head, domains [2]string, archives [2]VerifiedArchive) error {
	first, second := archives[0], archives[1]
	if first.Peer != "" {
		if first.NativeDomain != "" || second.NativeDomain != "" || second.Peer == "" || second.Peer == first.Peer {
			return errors.New("two distinct Archive peers required")
		}
	} else if second.Peer != "" || first.NativeDomain != domains[0] || second.NativeDomain != domains[1] {
		return errors.New("two independent native Archive mounts required")
	}
	published, err := n.PublicationRoot(head)
	if err != nil {
		return err
	}
	applied := n.image.GenesisAnchorRoot()
	origin := n.image.FrozenExecution().OriginStorageRoot
	if n.historyBase != nil && head.E == n.historyBase.Head.E {
		applied = n.historyBase.Source.applied
		origin = n.historyBase.OriginStorageRoot
	} else if head.E > n.image.Execution.Number {
		// Older execution state may have rotated away. Its two independently
		// reconstructed Origin roots must still agree.
		origin = first.Cursor.OriginStorageRoot
		if head.E == n.head.E {
			origin = n.frozen.OriginStorageRoot
		}
		header := n.GetHeader(head.ExecutionHash, head.E)
		if header == nil {
			return errors.New("missing native archive endpoint execution header")
		}
		applied, err = n.readView().PublicationRoot(n.GetHeader(header.ParentHash, head.E-1))
		if err != nil {
			return err
		}
	}
	for _, archive := range archives {
		cur := archive.Cursor
		if cur.Head != head || cur.Published.BaseFee == nil || cur.Published.BlobFee == nil || cur.Applied != applied ||
			cur.OriginStorageRoot == (common.Hash{}) || cur.OriginStorageRoot != origin {
			return errors.New("native archive does not match the installed endpoint")
		}
		root, err := n.image.AnchorRoot(cur.Published)
		if err != nil || root != published {
			return errors.Join(err, errors.New("native archive publication differs from installed endpoint"))
		}
	}
	return nil
}

func (n *Node) checkHistoryDuties(start, end uint64) error {
	if n.halted {
		return errors.New("history maintenance halted")
	}
	if conflict, err := storage.HasConflictEvidence(n.cl); err != nil || conflict {
		return errors.Join(err, errors.New("preserving conflicting history"))
	}
	if err := n.checkSourceArchiveActive(); err != nil {
		return err
	}
	if err := n.checkPendingRange(); err != nil {
		return err
	}
	for _, key := range []string{storage.PendingExecutionRootKey, rangeProgressKey} {
		if pending, err := n.cl.Has([]byte(key)); err != nil || pending {
			return errors.Join(err, errors.New("pending history installation"))
		}
	}
	if auction, err := storage.ReadObservedAuction(n.cl, n.image.Schedule); err != nil || auction != nil || n.observed != nil {
		return errors.Join(err, errors.New("preserving active history candidate"))
	}
	if header, err := storage.ReadObservedHeader(n.cl); err != nil || header != nil {
		return errors.Join(err, errors.New("preserving uninstalled signed header"))
	}
	return n.CheckSignaturePins(start, end)
}

func (n *History) recordHistoryRelease(rows ethdb.Batch, p HistoryProgress, r HistoryArchiveReceipt, release storage.SourceRelease) error {
	r.Released, r.Retained, r.Bytes = release.Released, release.Retained, release.Bytes
	if r.Preserved {
		// Never charge an earlier candidate release to a native-only range.
		// Carry it unchanged until the next approved interval.
		if p.Through == r.EndHeight || r.Released != 0 || r.Bytes != 0 || len(release.Deferred) != 0 {
			return errors.New("invalid native-only history release")
		}
	} else if p.Through == r.EndHeight {
		// An audit reopens only deferred candidates. Keep this settlement's
		// earlier releases and other shared objects in the same receipt.
		prior, err := n.HistoryArchiveReceipt(r.BatchCommitment)
		deferred := uint64(len(p.Deferred))
		if err != nil || prior == nil || prior.Preserved != r.Preserved || prior.Retained < deferred {
			return errors.Join(err, errors.New("invalid history audit receipt"))
		}
		r.Released += prior.Released
		r.Bytes += prior.Bytes
		r.Retained += prior.Retained - deferred
	}
	if !r.Preserved {
		p.Deferred = release.Deferred
	}
	p.Through, p.Window, p.Preserved = r.EndHeight, r.Window, r.Preserved
	p.AcceptedID, p.BatchCommitment, p.Domains, p.Archives = r.AcceptedID, r.BatchCommitment, r.Domains, r.Archives
	p.Released += release.Released
	p.Bytes += release.Bytes
	p.Retained = r.Retained
	receipt, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := rows.Put(historyReceiptKey(r.BatchCommitment), receipt); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return rows.Put([]byte(historyPruneKey), raw)
}

// A repeated audit only revisits candidate copies. A manually restored
// historical proof has its own fresh direct reference and remains available.
func (n *Node) historyUses(ctx context.Context, work *workingState, rows ethdb.Batch, supplied RecoveredAnchors, p HistoryProgress, r HistoryArchiveReceipt) ([]storage.SourceUse, error) {
	var uses []storage.SourceUse
	if !r.Preserved {
		for _, h := range p.Deferred {
			use, err := n.historyUse(ctx, work, rows, h, false, true)
			if err != nil {
				return nil, err
			}
			uses = append(uses, use)
		}
	}
	if p.Through == r.EndHeight {
		return uses, nil
	}
	work.recoveredAnchors = supplied
	for h := r.StartHeight; ; h++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		use, err := n.historyUse(ctx, work, rows, h, r.Preserved, false)
		if err != nil {
			return nil, fmt.Errorf("checking installed history H%d: %w", h, err)
		}
		if use.Height != 0 {
			uses = append(uses, use)
		}
		if h == r.EndHeight {
			break
		}
	}
	return uses, nil
}

func (n *Node) historyUse(ctx context.Context, w *workingState, rows ethdb.Batch, h uint64, preserve, deferred bool) (storage.SourceUse, error) {
	var zero storage.SourceUse
	stored, err := w.loadReplay(ctx, h)
	if err != nil {
		return zero, err
	}
	if deferred && !stored.recovered {
		return zero, errors.New("unapproved deferred history")
	}
	r := stored.row.Public()
	if err := storage.CheckInstalledReplay(w.cl, r); err != nil {
		return zero, err
	}
	build := r.Body().BuildContext()
	if err := w.image.Schedule.CheckProduction(build, r.Body().Attempt()); err != nil {
		return zero, err
	}
	installed, err := n.Records().InstalledHeadAt(h - 1)
	if err != nil || installed != build.Parent {
		return zero, errors.Join(err, errors.New("installed UPDATE parent changed"))
	}
	parent, err := n.PublicationRoot(build.Parent)
	if err != nil {
		return zero, err
	}
	base, err := w.historyAnchor(rows, parent)
	if err != nil {
		return zero, err
	}
	if err := stored.checkHistoryLink(w.cl, parent); err != nil {
		return zero, err
	}
	linked, err := w.cl.Has(storage.ArchiveSourceKey(h))
	if err != nil {
		return zero, err
	}
	if update, _ := r.Publication(parent); !update {
		if linked || deferred {
			return zero, errors.New("unexpected INHERIT reference")
		}
		return zero, nil
	}
	plan := build.PublicationPlan
	anchor, err := w.historyAnchor(rows, plan)
	if err != nil {
		return zero, err
	}
	expected, err := w.image.UpdateRoot(build, anchor)
	if err != nil || expected != plan || anchor.BeaconSlot <= base.BeaconSlot || anchor.Number <= base.Number {
		return zero, errors.Join(err, errors.New("invalid installed UPDATE"))
	}
	if err := checkReplayEndpoint(w.image, w.cl, anchor, h); err != nil {
		return zero, err
	}
	if preserve {
		raw, err := storage.ReadArchiveSource(w.cl, h)
		if err != nil {
			return zero, err
		}
		var proof l1source.History
		if err := json.Unmarshal(raw, &proof); err != nil {
			return zero, err
		}
		if err := w.validateUpdateHistory(build, parent, &proof); err != nil {
			return zero, err
		}
	}
	if !linked && !deferred {
		return zero, nil
	}
	return storage.SourceUse{Height: h, Slot: anchor.BeaconSlot, Parent: parent, Plan: plan, Deferred: deferred}, nil
}
