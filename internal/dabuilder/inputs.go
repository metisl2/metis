package dabuilder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/settlementview"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

// ExportOptions selects output files and, for a settled range, an optional
// offline publication proof ending at the last selected Batch.
type ExportOptions struct {
	Blobs, Transitions string
	L1Evidence         string
	AcceptedID         common.Hash
}

// ExportInputs verifies Prepared data against the installed node and
// publishes each requested output only after checking the complete range.
func ExportInputs(ctx context.Context, out io.Writer, db, dir, source, route string, opts ExportOptions, ids []common.Hash) error {
	img, err := genesis.BuildApproved(source, "contracts/out")
	if err != nil {
		return err
	}
	n, err := metisnode.OpenNodeContext(ctx, dir, img)
	if err != nil {
		return err
	}
	defer func() { _ = n.Close() }()
	a, err := da.OpenArchive(db, true)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	selected, manifests, err := loadPreparedRange(a, img.NetworkInstanceID(), ids)
	if err != nil {
		return err
	}
	claims, err := manifests.Claims(img.Schedule)
	if err != nil {
		return err
	}
	target, err := opts.target(ctx, img, n.History(), route, manifests)
	if err != nil {
		return err
	}
	type output struct {
		path string
		file *os.File
	}
	blobs, transitions := output{path: opts.Blobs}, output{path: opts.Transitions}
	outputs := []*output{&blobs, &transitions}
	for _, o := range outputs {
		if o.path == "" {
			continue
		}
		o.path, err = filepath.Abs(o.path)
		if err != nil {
			return err
		}
		if o == &transitions && o.path == blobs.path {
			return errors.New("blob and transition outputs must differ")
		}
		o.file, err = os.CreateTemp(filepath.Dir(o.path), ".inputs-*")
		if err != nil {
			return err
		}
		defer func() { _ = o.file.Close(); _ = os.Remove(o.file.Name()) }()
	}
	facts, openings, err := exportBatches(ctx, n, a, selected, img.Schedule, blobs.file, transitions.file)
	if err != nil {
		return err
	}
	parent := selected[0].Parent
	post, err := n.Records().InstalledHeadAt(manifests.Last().EndHeight)
	if err != nil {
		return err
	}
	if post.BlockID != manifests.Last().LastBlockID {
		return errors.New("prepared head differs from installed replay")
	}
	parentBox, err := n.InstalledOutbox(parent)
	if err != nil {
		return err
	}
	postBox, err := n.InstalledOutbox(post)
	if err != nil {
		return err
	}
	for _, output := range outputs {
		if output.file == nil {
			continue
		}
		if err := output.file.Close(); err != nil {
			return err
		}
		if err := os.Rename(output.file.Name(), output.path); err != nil {
			return err
		}
	}
	return json.NewEncoder(out).Encode(struct {
		Prepared                 []da.Prepared
		PublishedOpenings        []genesis.PublishedOpening
		Target                   da.SettlementTarget
		Parent, Post             protocol.Head
		ParentOutbox, PostOutbox protocol.OutboxCheckpoint
		Facts                    []prover.HistoryFact
		da.SettlementClaims
	}{selected, openings, target, parent, post, parentBox, postBox, facts, claims})
}

func (opts ExportOptions) target(ctx context.Context, img *genesis.Image, history *metisnode.History, route string, manifests da.SettledManifests) (da.SettlementTarget, error) {
	var target da.SettlementTarget
	if opts.L1Evidence == "" && opts.AcceptedID == (common.Hash{}) {
		view, err := settlementview.Read(ctx, route, img)
		if err != nil {
			return target, err
		}
		return prepared.Target(view), nil
	}
	prefix, err := publication.VerifyFinalized(ctx, img, route, opts.L1Evidence, manifests.Last().EndHeight, opts.AcceptedID, publication.ExactEndpoint)
	if err != nil {
		return target, err
	}
	if err := matchFinalizedExport(history, prefix, manifests); err != nil {
		return target, err
	}
	evidence, err := prefix[len(prefix)-1].FinalizedEvidence()
	if err != nil {
		return target, err
	}
	authority := img.SourceAuthority()
	return da.SettlementTarget{ChainID: authority.Chain.ChainID.String(), GenesisHash: authority.Genesis, Address: evidence.Route().Address, Instance: evidence.Route().Instance}, nil
}

func matchFinalizedExport(history *metisnode.History, prefix []publication.Settlement, manifests da.SettledManifests) error {
	// A local export may join several Accepted intervals. Check the exact
	// published partition and every included endpoint, including its Outbox.
	first, i := manifests.First().StartHeight, 0
	for _, settlement := range prefix {
		if settlement.Accepted.H < first {
			continue
		}
		if _, match, err := history.MatchAnchor(settlement.Accepted.StateAnchor); err != nil || match != metisnode.AnchorMatched {
			return errors.Join(err, errors.New("export differs from installed Accepted endpoint"))
		}
		for _, batch := range settlement.Batches {
			if batch.Manifest.EndHeight < first {
				continue
			}
			if i >= len(manifests) || manifests[i] != batch.Manifest {
				return errors.New("prepared range differs from finalized publication")
			}
			i++
		}
	}
	if i != len(manifests) {
		return errors.New("incomplete finalized publication for Prepared range")
	}
	return nil
}

func loadPreparedRange(a *da.Archive, network common.Hash, ids []common.Hash) ([]da.Prepared, da.SettledManifests, error) {
	selected := make([]da.Prepared, len(ids))
	manifests := make(da.SettledManifests, len(ids))
	for i, id := range ids {
		p, err := a.Get(id)
		if err != nil {
			return nil, nil, err
		}
		if network != p.Manifest.NetworkInstanceID {
			return nil, nil, errors.New("settlement target is for a different Metis network")
		}
		selected[i], manifests[i] = p, p.Manifest
	}
	return selected, manifests, nil
}

func exportBatches(ctx context.Context, n *metisnode.Node, a *da.Archive, prepared []da.Prepared, schedule protocol.Schedule, blobsOut, transitions *os.File) ([]prover.HistoryFact, []genesis.PublishedOpening, error) {
	openings := make([]genesis.PublishedOpening, len(prepared))
	var facts []prover.HistoryFact
	for i, p := range prepared {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		parent, err := n.Records().InstalledHeadAt(p.Manifest.StartHeight - 1)
		if err != nil {
			return nil, nil, err
		}
		if parent != p.Parent {
			return nil, nil, errors.New("prepared parent differs from installed replay")
		}
		blobs, records, opening, err := recoverPrepared(a, p, schedule)
		if err != nil {
			return nil, nil, err
		}
		openings[i] = opening
		if transitions != nil {
			if err := attachPreparedCandidates(a, p.ID, records); err != nil {
				return nil, nil, err
			}
		}
		current, err := rangeFacts(ctx, n, records, transitions)
		if err != nil {
			return nil, nil, err
		}
		facts = append(facts, current...)
		if blobsOut != nil {
			for i := range blobs {
				if _, err := blobsOut.Write(blobs[i][:]); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	facts, err := prover.CanonicalFacts(facts)
	return facts, openings, err
}

// Private State exports use only the originals frozen under this BatchID.
func attachPreparedCandidates(a *da.Archive, id common.Hash, records []protocol.ReplayRecord) error {
	for j, r := range records {
		if !r.PublicOnly() {
			continue
		}
		original, err := a.PreparedInput(id, r.Header.Height, da.InvalidCandidateInput)
		if err != nil {
			return fmt.Errorf("batch %s invalid candidate H%d: %w", id, r.Header.Height, err)
		}
		records[j], err = r.WithCandidate(original)
		if err != nil {
			return err
		}
	}
	return nil
}

// Process a single Batch at a time. Recovery recomputes each full Blob's KZG
// commitment, verifies the ordered index and both canonical replay folds.
func recoverPrepared(a *da.Archive, p da.Prepared, schedule protocol.Schedule) ([]kzg4844.Blob, []protocol.ReplayRecord, genesis.PublishedOpening, error) {
	opening, err := a.PreparedOpening(p.ID)
	if err != nil {
		return nil, nil, genesis.PublishedOpening{}, err
	}
	blobs := make([]kzg4844.Blob, len(p.BlobVersionedHashes))
	for i := range blobs {
		blob, err := a.Blob(p.ID, uint32(i))
		if err != nil {
			return nil, nil, genesis.PublishedOpening{}, err
		}
		blobs[i] = blob
	}
	records, err := da.RecoverIndexedBatch(p.Manifest, blobs, p.BlobVersionedHashes, schedule, opening.ParentPublishedAnchorRoot)
	if err != nil {
		return nil, nil, genesis.PublishedOpening{}, err
	}
	return blobs, records, opening, nil
}

func rangeFacts(ctx context.Context, n *metisnode.Node, records []protocol.ReplayRecord, transitions *os.File) ([]prover.HistoryFact, error) {
	view := n.History()
	var facts []prover.HistoryFact
	for i := range records {
		decoded := &records[i]
		if transitions != nil {
			if err := view.WriteTransition(ctx, transitions, decoded); err != nil {
				return nil, err
			}
		} else {
			inputs, err := view.Records().InstalledReplay(decoded.Header.Height)
			if err != nil {
				return nil, err
			}
			if !inputs.EqualPublic(decoded) {
				return nil, errors.New("replay inputs differ from installed history")
			}
		}
		input, err := n.SourceInput(decoded.BuildContext().PublicationPlan)
		if err != nil {
			return nil, err
		}
		candidate, err := genesis.OpenPublishedAnchor(input, decoded.BuildContext().PublicationPlan)
		if err != nil {
			return nil, err
		}
		parent, err := view.InstalledPublication(decoded.BuildContext().Parent.H)
		if err != nil {
			return nil, err
		}
		if parent == nil || parent.Head != decoded.BuildContext().Parent {
			return nil, errors.New("unmatched parent publication")
		}
		facts = append(facts, prover.HistoryFact{Slot: candidate.BeaconSlot, BeaconRoot: candidate.BeaconRoot, ExecutionHash: candidate.Origin.BlockHash},
			prover.HistoryFact{Slot: parent.BeaconSlot, BeaconRoot: parent.BeaconRoot, ExecutionHash: parent.ExecutionHash})
	}
	return prover.CanonicalFacts(facts)
}
