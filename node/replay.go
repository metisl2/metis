package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

// Replay evidence stays scoped to verification and the WAL installation.
type replaySource struct {
	root    common.Hash
	anchor  l1source.Anchor
	history l1source.History
}

func (n *workingState) prepareReplaySource(raw []byte, target common.Hash, halt func(*l1source.History) error) error {
	if len(raw) == 0 {
		return nil
	}
	var h l1source.History
	if err := json.Unmarshal(raw, &h); err != nil {
		return err
	}
	source, err := n.verifySourceHistory(&h, target, halt)
	if err != nil {
		return err
	}
	if source.beaconOnly || source.root != target {
		return errors.New("replay source differs from signed publication plan")
	}
	if n.l1Archive != nil {
		if err := n.l1Archive.CheckReplayWitness(n.source.parentRoot, source.root, &h); err != nil {
			if errors.Is(err, l1source.ErrFinalityConflict) {
				proof, readErr := n.l1Archive.Conflict()
				if proof != nil {
					return errors.Join(err, halt(proof))
				}
				return errors.Join(err, readErr)
			}
			return err
		}
	}
	n.replaySource = &replaySource{source.root, source.anchor, h}
	return nil
}

var ErrInvalidSignedReplay = errors.New("invalid signed replay record")

// ReplaySigned installs a record by executing it once against the local parent.
// A non-nil matches function binds the decoded header to the network request
// before the record can advance the head or serve as conflict evidence.
func (n *Node) ReplaySigned(ctx context.Context, b storage.SignedReplay, matches func(protocol.ResultHeader) bool, signer *rolesigner.Signer, observed *protocol.PublicAuction, retainReceipt func(protocol.SignedHeader) error) (protocol.SignedHeader, error) {
	if n.halted {
		return protocol.SignedHeader{}, consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeRecord(b.Record)
	if err != nil {
		return protocol.SignedHeader{}, errors.Join(ErrInvalidSignedReplay, err)
	}
	if matches != nil && !matches(r.Header) {
		return protocol.SignedHeader{}, ErrInvalidSignedReplay
	}
	signed := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
	if r.Header.Height <= n.head.H {
		err := n.checkInstalledRecord(b.Record, r)
		if err == nil && retainReceipt != nil && r.Header.Height == n.head.H {
			err = retainReceipt(signed)
		}
		return signed, err
	}
	if r.Header.Height != n.head.H+1 {
		return signed, errors.New("nonconsecutive history")
	}
	if err := n.prepareReplaySource(b.Source, r.BuildContext().PublicationPlan, n.haltSource); err != nil {
		return signed, err
	}
	defer func() { n.replaySource = nil }()
	return signed, n.importRecord(ctx, b.Record, r, func(verified *protocol.Record, _ protocol.Head) error {
		if err := n.checkReplayAuction(verified, signer, observed); err != nil {
			return err
		}
		if retainReceipt != nil {
			return retainReceipt(signed)
		}
		return nil
	})
}

// ReplayBundle checks already installed records for signed conflicts and
// independently verifies the witness before installing a consecutive successor.
func (n *Node) ReplayBundle(ctx context.Context, b storage.ReplayBundle, signer *rolesigner.Signer, observed *protocol.PublicAuction) (protocol.SignedHeader, error) {
	if n.halted {
		return protocol.SignedHeader{}, consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeRecord(b.Record)
	if err != nil {
		return protocol.SignedHeader{}, err
	}
	signed := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
	if r.Header.Height <= n.head.H {
		return signed, n.importRecord(ctx, b.Record, r, nil)
	}
	if r.Header.Height != n.head.H+1 {
		return signed, errors.New("nonconsecutive history")
	}
	return signed, n.replayNext(ctx, b, r, signer, observed)
}

func (n *Node) replayNext(ctx context.Context, b storage.ReplayBundle, r *protocol.Record, signer *rolesigner.Signer, observed *protocol.PublicAuction) error {
	if err := n.prepareReplaySource(b.Source, r.BuildContext().PublicationPlan, n.haltSource); err != nil {
		return err
	}
	defer func() { n.replaySource = nil }()
	verifyCtx, end := telemetry.Start(ctx, "sync", "replay_verify")
	expected, err := n.verifyAuctionWitness(verifyCtx, r, b.Witness, signer, observed)
	end(telemetry.Result(err))
	if err != nil {
		return err
	}
	return n.importRecord(ctx, b.Record, r, matchReplayHead(expected))
}

func matchReplayHead(expected protocol.Head) func(*protocol.Record, protocol.Head) error {
	return func(_ *protocol.Record, actual protocol.Head) error {
		if actual != expected {
			return errors.New("independent replay differs")
		}
		return nil
	}
}

// ReplayDirectory resumes at the installed head and binds each file to its height.
func (n *Node) ReplayDirectory(ctx context.Context, dir string, count uint64, signer *rolesigner.Signer) error {
	disk, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = disk.Close() }()
	return n.ReplayArchive(ctx, count, signer, func(h uint64) (storage.ReplayBundle, error) {
		return storage.ReadReplayBundle(disk, h)
	}, nil)
}

// ReplayArchive verifies each numbered successor from a single source. During
// prune verification, installedID authenticates its signed header against the
// original node and returns the committed ID before the witness is consumed.
func (n *Node) ReplayArchive(ctx context.Context, through uint64, signer *rolesigner.Signer, load func(uint64) (storage.ReplayBundle, error), installedID func(protocol.SignedHeader) (common.Hash, error)) error {
	for n.head.H < through {
		if n.halted {
			return consensus.ErrSafetyHalt
		}
		h := n.head.H + 1
		b, err := load(h)
		if err != nil {
			return err
		}
		r, err := protocol.DecodeRecord(b.Record)
		if err != nil {
			return fmt.Errorf("record at %d: %w", h, err)
		}
		if r.Header.Height != h {
			return fmt.Errorf("archive returned height %d for %d", r.Header.Height, h)
		}
		var want common.Hash
		if installedID != nil {
			want, err = installedID(protocol.SignedHeader{Header: r.Header, Signature: r.Signature})
			if err != nil {
				return err
			}
		}
		if err = n.replayNext(ctx, b, r, signer, nil); err != nil {
			return fmt.Errorf("replay height %d: %w", h, err)
		}
		if installedID != nil && n.head.BlockID != want {
			return fmt.Errorf("archive differs at height %d", h)
		}
	}
	return nil
}

func (n *Node) ExportSignedReplay(h uint64) (storage.SignedReplay, error) {
	record, err := n.Records().InstalledRecord(h)
	if err != nil {
		return storage.SignedReplay{}, err
	}
	source, err := storage.ReadArchiveSource(n.cl, h)
	return storage.SignedReplay{Record: record, Source: source}, err
}

func (n *History) ExportBundle(h uint64) (storage.ReplayBundle, error) {
	record, witness, err := n.Export(h)
	if err != nil {
		return storage.ReplayBundle{}, err
	}
	source, err := storage.ReadArchiveSource(n.cl, h)
	return storage.ReplayBundle{Record: record, Witness: witness, Source: source}, err
}

// ExportReplayPart reads only the base record/source or one bounded Witness segment.
// part zero selects the base; segments are numbered from one on the wire.
func (n *Node) ExportReplayPart(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
	var b storage.ReplayBundle
	var index storage.WitnessIndex
	if h == 0 || h > n.head.H {
		return b, index, errors.New("height outside installed history")
	}
	index, err := storage.ReadWitnessIndex(n.cl, h)
	if err != nil {
		return b, index, err
	}
	if part != 0 {
		size, err := index.SizeAt(part - 1)
		if err != nil {
			return b, index, err
		}
		b.Witness, err = storage.ReadWitnessPart(n.cl, h, part-1)
		if err == nil && uint64(len(b.Witness)) != size {
			err = errors.New("incomplete stored witness")
		}
		return b, index, err
	}
	if index.Length == 0 {
		b, err = n.ExportBundle(h)
		if errors.Is(err, storage.ErrSignedRecordUnavailable) {
			b.Witness, err = storage.ReadWitness(context.Background(), n.cl, h)
			if err == nil {
				b.Source, err = storage.ReadArchiveSource(n.cl, h)
			}
		}
		if err != nil || len(b.Witness) <= storage.WitnessSegmentBytes {
			return b, index, err
		}
		// An installed archive can predate segmented storage. Index its immutable
		// existing bytes once so subsequent chunk requests read only one row.
		rows := n.cl.NewBatch()
		if err = storage.PutWitness(rows, h, b.Witness); err != nil {
			return b, index, err
		}
		if err = rows.Write(); err != nil {
			return b, index, err
		}
		index, err = storage.ReadWitnessIndex(n.cl, h)
		b.Witness = nil
		return b, index, err
	}
	b.Record, err = n.Records().InstalledRecord(h)
	if errors.Is(err, storage.ErrSignedRecordUnavailable) {
		err = nil
	}
	if err == nil {
		b.Source, err = storage.ReadArchiveSource(n.cl, h)
	}
	return b, index, err
}

// Archive includes the execution material used by independent clients.
type Archive struct {
	Candidate *consensus.CandidateOpening `json:",omitempty"`
	storage.ReplayBundle
	Header, BAL        []byte
	Head               protocol.Head
	GenesisBlockID     common.Hash
	KeyRevealWitnesses []byte `json:",omitempty"`
}

// ExportArchive uses only the published CL and EL stores, which survive state rotation.
func (n *History) ExportArchive(ctx context.Context, h uint64) (Archive, error) {
	if err := ctx.Err(); err != nil {
		return Archive{}, err
	}
	b, err := n.ExportBundle(h)
	if err != nil {
		return Archive{}, err
	}
	r, err := protocol.DecodeRecord(b.Record)
	if err != nil {
		return Archive{}, err
	}
	head, err := n.Records().HeadAt(r.Header)
	if err != nil {
		return Archive{}, err
	}
	a := Archive{ReplayBundle: b, Head: head, GenesisBlockID: n.image.Commitments.GenesisBlockID}
	if len(r.KeyRevealWitnesses) != 0 {
		a.KeyRevealWitnesses, err = protocol.MarshalSSZ(&r.KeyRevealWitnesses)
		if err != nil {
			return Archive{}, err
		}
	}
	if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
		a.Header, a.BAL, err = storage.NewExecution(n.el, n.cl).ReplayMaterial(head.ExecutionHash, head.E, n.head.E)
	} else if r.Decision.Predicate == consensus.InvalidExecutionHash || r.Decision.Predicate == consensus.InvalidExecutionBlockSize {
		raw, err := n.cl.Get(storage.CandidateKey(h))
		if err != nil {
			return Archive{}, err
		}
		a.Candidate = new(consensus.CandidateOpening)
		if err := rlp.DecodeBytes(raw, a.Candidate); err != nil {
			return Archive{}, err
		}
	}
	return a, err
}
