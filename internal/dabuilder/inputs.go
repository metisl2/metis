package dabuilder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/settlementview"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

// InputFiles selects optional local artifacts for the same frozen range.
type InputFiles struct{ Blobs, Transitions string }

// ExportInputs verifies Prepared data against the installed node and
// publishes each requested output only after checking the complete range.
func ExportInputs(ctx context.Context, out io.Writer, db, dir, source, route string, files InputFiles, ids []common.Hash) error {
	img, err := genesis.BuildApproved(source, "contracts/out")
	if err != nil {
		return err
	}
	n, err := metisnode.OpenNodeContext(ctx, dir, img)
	if err != nil {
		return err
	}
	defer func() { _ = n.Close() }()
	if n.Halted() {
		return consensus.ErrSafetyHalt
	}
	a, err := da.OpenArchive(db, true)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	view, err := settlementview.Read(ctx, route, img)
	if err != nil {
		return err
	}
	selected, manifests, err := loadPreparedRange(a, view.Network, ids)
	if err != nil {
		return err
	}
	claims, err := manifests.Claims(img.Schedule)
	if err != nil {
		return err
	}
	type output struct {
		path string
		file *os.File
	}
	blobs, transitions := output{path: files.Blobs}, output{path: files.Transitions}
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
	}{selected, openings, prepared.Target(view), parent, post, parentBox, postBox, facts, claims})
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
	var facts []prover.HistoryFact
	openings := make([]genesis.PublishedOpening, 0, len(prepared))
	for _, p := range prepared {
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
		opening, err := a.PreparedOpening(p.ID)
		if err != nil {
			return nil, nil, err
		}
		pub, err := n.History().InstalledPublication(parent.H)
		if err != nil || pub == nil || pub.Head != parent || pub.AnchorRoot != opening.ParentPublishedAnchorRoot {
			return nil, nil, errors.Join(err, errors.New("prepared Published opening differs from installed parent"))
		}
		openings = append(openings, opening)
		blobs, records, err := recoverPrepared(a, p, schedule, opening.ParentPublishedAnchorRoot)
		if err != nil {
			return nil, nil, err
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

// Process a single Batch at a time. Recovery recomputes each full Blob's KZG
// commitment, verifies the ordered index and both canonical replay folds.
func recoverPrepared(a *da.Archive, p da.Prepared, schedule protocol.Schedule, published common.Hash) ([]kzg4844.Blob, []da.ReplayEntry, error) {
	blobs := make([]kzg4844.Blob, len(p.BlobVersionedHashes))
	for i := range blobs {
		blob, err := a.Blob(p.ID, uint32(i))
		if err != nil {
			return nil, nil, err
		}
		blobs[i] = blob
	}
	records, _, err := da.RecoverBatchWithKeys(p.Manifest, blobs, p.BlobVersionedHashes, schedule, published)
	return blobs, records, err
}

func rangeFacts(ctx context.Context, n *metisnode.Node, records []da.ReplayEntry, transitions *os.File) ([]prover.HistoryFact, error) {
	view := n.History()
	var facts []prover.HistoryFact
	for i := range records {
		decoded := &records[i].ReplayRecord
		if transitions != nil {
			if err := view.WriteTransition(ctx, transitions, decoded); err != nil {
				return nil, err
			}
		} else {
			inputs, err := view.Records().InstalledReplay(decoded.Header.Height)
			if err != nil {
				return nil, err
			}
			if !inputs.EqualInputs(decoded) {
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
		if update, _ := decoded.Publication(parent.AnchorRoot); update && !bytes.Equal(records[i].Anchor, input) {
			return nil, errors.New("UPDATE Anchor differs from native source input")
		}
		facts = append(facts, prover.HistoryFact{Slot: candidate.BeaconSlot, BeaconRoot: candidate.BeaconRoot, ExecutionHash: candidate.Origin.BlockHash},
			prover.HistoryFact{Slot: parent.BeaconSlot, BeaconRoot: parent.BeaconRoot, ExecutionHash: parent.ExecutionHash})
	}
	return prover.CanonicalFacts(facts)
}
