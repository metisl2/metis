package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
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

func (n *Node) prepareReplaySource(raw []byte, target common.Hash) error {
	return n.confirmRecoveryFailure(n.working().prepareReplaySource(raw, target, n.haltSource))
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

// A delayed publication can overlap a height already installed by sync.
// The signed record is idempotent, but any supplied Source is still an
// independent observation against that height's original parent.
func (n *Node) checkInstalledReplay(raw, source []byte, r *protocol.Record) error {
	if err := n.checkInstalledRecord(raw, r); err != nil || len(source) == 0 {
		return err
	}
	var h l1source.History
	if err := json.Unmarshal(source, &h); err != nil {
		return err
	}
	replay, err := r.ReplayInputs()
	if err != nil {
		return err
	}
	return n.checkReplayHistory(&h, &replay)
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
		err := n.checkInstalledReplay(b.Record, b.Source, r)
		if err == nil && retainReceipt != nil && r.Header.Height == n.head.H {
			err = retainReceipt(signed)
		}
		return signed, err
	}
	if r.Header.Height != n.head.H+1 {
		return signed, errors.New("nonconsecutive history")
	}
	if err := n.prepareReplaySource(b.Source, r.BuildContext().PublicationPlan); err != nil {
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
		return signed, n.checkInstalledReplay(b.Record, b.Source, r)
	}
	if r.Header.Height != n.head.H+1 {
		return signed, errors.New("nonconsecutive history")
	}
	return signed, n.replayNext(ctx, b, r, signer, observed)
}

func (n *Node) replayNext(ctx context.Context, b storage.ReplayBundle, r *protocol.Record, signer *rolesigner.Signer, observed *protocol.PublicAuction) error {
	if err := n.prepareReplaySource(b.Source, r.BuildContext().PublicationPlan); err != nil {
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

func (n *History) ExportSignedReplay(h uint64) (storage.SignedReplay, error) {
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
// The history server serializes lazy segmentation with Witness pruning.
func (n *History) ExportReplayPart(h, part uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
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

// TransitionWitness is independent of the detached signing archive.
// An inherited execution head does not imply a second execution at this H.
type TransitionWitness struct {
	Head            protocol.Head
	Witness, Source []byte
	Opening         ExecutionOpening
}

// A nil opening denotes a CL-only height without a candidate execution.
type ExecutionOpening interface{ executionOpening() }
type NormalOpening struct {
	consensus.CandidateOpening
	BAL []byte
}
type PenaltyOpening consensus.CandidateOpening

func (NormalOpening) executionOpening()  {}
func (PenaltyOpening) executionOpening() {}

// TransitionWitness opens a single installed record, including the source
// actually considered by the attempt, even for a rejected UPDATE.
func (n *History) TransitionWitness(ctx context.Context, record *protocol.ReplayRecord) (TransitionWitness, error) {
	if err := ctx.Err(); err != nil {
		return TransitionWitness{}, err
	}
	h := record.Header.Height
	local, err := n.Records().WithContext(ctx).InstalledReplay(h)
	if err != nil {
		return TransitionWitness{}, fmt.Errorf("replay at H%d: %w", h, err)
	}
	if !local.EqualInputs(record) {
		return TransitionWitness{}, fmt.Errorf("replay at H%d differs from installed history", h)
	}
	return n.openTransition(ctx, &local, nil)
}

// WriteTransition streams one conditional STF input. The decision in
// Replay selects the execution opening. An inherited EL head never supplies
// requests for a CL-only decision. Signing material is intentionally absent.
func (n *History) WriteTransition(ctx context.Context, out io.Writer, record *protocol.ReplayRecord) error {
	material, err := n.TransitionWitness(ctx, record)
	if err != nil {
		return err
	}
	return writeTransition(out, record, material)
}

func writeTransition(out io.Writer, record *protocol.ReplayRecord, material TransitionWitness) error {
	raw, err := protocol.MarshalSSZ(record)
	if err != nil {
		return err
	}
	var opening consensus.CandidateOpening
	var bal hexutil.Bytes
	switch o := material.Opening.(type) {
	case NormalOpening:
		opening, bal = o.CandidateOpening, o.BAL
	case PenaltyOpening:
		opening = consensus.CandidateOpening(o)
	}
	requests := make([]hexutil.Bytes, len(opening.Requests))
	for i, b := range opening.Requests {
		requests[i] = b
	}
	return json.NewEncoder(out).Encode(struct {
		Replay, Witness, Header hexutil.Bytes
		Requests                []hexutil.Bytes
		BAL                     hexutil.Bytes   `json:",omitempty"`
		Source                  json.RawMessage `json:",omitempty"`
	}{raw, material.Witness, opening.Header, requests, bal, material.Source})
}

func (n *History) openTransition(ctx context.Context, record *protocol.ReplayRecord, parent *protocol.SourcePublication) (out TransitionWitness, err error) {
	h := record.Header.Height
	defer func() {
		if err != nil {
			out = TransitionWitness{}
			err = fmt.Errorf("transition at H%d: %w", h, err)
		}
	}()
	// Callers have authenticated this exact input on the pinned
	// view. Bind its header directly to the installed commit and EL
	// header without opening the same evidence again for its BlockID.
	out.Head, err = n.rawRecords().HeadAt(record.Header)
	if err != nil {
		return out, err
	}
	out.Witness, err = storage.ReadWitness(ctx, n.cl, h)
	if err != nil {
		return out, fmt.Errorf("witness: %w", err)
	}
	out.Source, err = storage.ReadArchiveSource(n.cl, h)
	if err != nil {
		return out, fmt.Errorf("source: %w", err)
	}
	if len(out.Source) == 0 {
		if parent == nil {
			parent, err = n.WithContext(ctx).InstalledPublication(h - 1)
			if err != nil {
				return out, fmt.Errorf("parent publication: %w", err)
			}
		}
		if consensus.PlansUpdate(record, parent) {
			return out, errors.New("missing UPDATE history")
		}
	}

	switch {
	case protocol.CommitResult(record.Header.Kind) == protocol.Normal:
		db := storage.NewExecution(n.el, n.cl)
		var opening NormalOpening
		opening.Header, opening.BAL, err = db.ReplayMaterial(out.Head.ExecutionHash, out.Head.E, n.head.E)
		if err != nil {
			return out, err
		}
		if err := db.RequireReverseIndex(out.Head.ExecutionHash); err != nil {
			return out, fmt.Errorf("requests: %w", err)
		}
		opening.Requests, err = db.Requests(out.Head.ExecutionHash, n.head.E)
		if err != nil {
			return out, fmt.Errorf("requests: %w", err)
		}
		if err := opening.Check(); err != nil {
			return out, err
		}
		out.Opening = opening
	case consensus.ReplaysCandidate(record):
		raw, err := storage.ReadRequired(n.cl, storage.CandidateKey(h))
		if errors.Is(err, storage.ErrMissingRow) {
			return out, &execution.MissingHistory{Kind: "candidate opening", Unit: "H", Height: h}
		}
		if err != nil {
			return out, fmt.Errorf("penalty candidate: %w", err)
		}
		var opening PenaltyOpening
		if err := rlp.DecodeBytes(raw, &opening); err != nil {
			return out, err
		}
		if err := consensus.CandidateOpening(opening).Check(); err != nil {
			return out, err
		}
		out.Opening = opening
	}
	return out, nil
}

// Archive includes the execution material used by independent clients.
type Archive struct {
	Candidate *consensus.CandidateOpening `json:",omitempty"`
	storage.ReplayBundle
	Header, BAL        []byte
	Requests           [][]byte
	Head               protocol.Head
	GenesisBlockID     common.Hash
	KeyRevealWitnesses []byte `json:",omitempty"`
}

// ExportArchive uses only the published CL and EL stores, which survive state rotation.
func (n *History) ExportArchive(ctx context.Context, h uint64) (Archive, error) {
	if err := ctx.Err(); err != nil {
		return Archive{}, err
	}
	raw, err := n.Records().InstalledRecord(h)
	if err != nil {
		return Archive{}, err
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		return Archive{}, err
	}
	replay, err := r.ReplayInputs()
	if err != nil {
		return Archive{}, err
	}
	m, err := n.openTransition(ctx, &replay, nil)
	if err != nil {
		return Archive{}, err
	}
	a := Archive{Record: raw, Witness: m.Witness, Source: m.Source, Head: m.Head, GenesisBlockID: n.image.Commitments.GenesisBlockID}
	if len(r.KeyRevealWitnesses) != 0 {
		a.KeyRevealWitnesses, err = protocol.MarshalSSZ(&r.KeyRevealWitnesses)
		if err != nil {
			return Archive{}, err
		}
	}
	switch opening := m.Opening.(type) {
	case NormalOpening:
		a.Header, a.Requests, a.BAL = opening.Header, opening.Requests, opening.BAL
	case PenaltyOpening:
		a.Candidate = new(consensus.CandidateOpening(opening))
	}
	return a, nil
}
