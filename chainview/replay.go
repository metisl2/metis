package chainview

import (
	"context"
	"errors"
	"io"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/ethereum/go-ethereum/triedb/database"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

// Requests outside installed replay inputs.
var (
	ErrNoReplayInput   = errors.New("genesis has no replay input")
	ErrUnpublished     = errors.New("unpublished height")
	ErrWitnessPartSpan = errors.New("witness part outside witness")
)

// missingHistory names a required row the installed history no longer holds.
// Any other error, a failing database included, is its own.
func missingHistory(err error, kind string, height uint64) error {
	if errors.Is(err, storage.ErrMissingRow) {
		return &execution.MissingHistory{Kind: kind, Unit: "H", Height: height}
	}
	return err
}

// ReplayWitness locates the archived replay Witness of one height without loading it.
type ReplayWitness struct {
	Length uint64
	Hash   common.Hash // Keccak256 of the complete Witness bytes.
}

// ReplayInput is the retained material an independent replay of one height
// consumes, plus the L1 source state a resumed replay needs after that height.
type ReplayInput struct {
	Head protocol.Head

	// Record is the exact signed record, or nil for a height the node holds
	// only as the authenticated replay record it recovered without signatures.
	Record []byte

	// Replay is the SSZ protocol.ReplayRecord of the height: the record
	// without its signatures, which an unsigned replay consumes.
	Replay  []byte
	Witness ReplayWitness

	// Header is the execution header RLP of a NORMAL, else nil.
	Header []byte

	// CandidateHeader is the execution header RLP of the candidate this
	// height rejected for its execution hash or its block size, else nil.
	// It is kept with the Witness of the height.
	CandidateHeader []byte

	// Requests are the ordered execution requests that Header or
	// CandidateHeader commits to. It is nil when the height has neither.
	Requests [][]byte

	// History is the l1source.History JSON archived with this record, if any.
	History []byte

	// Published is the source publication installed at this height and
	// AnchorInput its SSZ preimage.
	Published   *protocol.SourcePublication
	AnchorInput []byte

	// PendingHistory authenticates the successor planned by this record but
	// not yet published by a NORMAL, else nil.
	PendingHistory []byte
}

// ReplayInput reads only installed rows; it never re-indexes or re-executes.
func (n *View) ReplayInput(ctx context.Context, height uint64) (*ReplayInput, error) {
	if err := n.checkReplayHeight(height); err != nil {
		return nil, err
	}
	raw, err := n.InstalledRecord(height)
	if err != nil && !errors.Is(err, ErrSignedRecordUnavailable) {
		return nil, missingHistory(err, "replay record", height)
	}
	r, err := n.InstalledReplay(height)
	if err != nil {
		return nil, missingHistory(err, "replay record", height)
	}
	replay, err := protocol.MarshalSSZ(&r)
	if err != nil {
		return nil, err
	}
	head, err := n.InstalledHeadAt(height)
	if err != nil {
		return nil, missingHistory(err, "header commit", height)
	}
	witness, err := n.replayWitness(ctx, height)
	if err != nil {
		return nil, err
	}
	in := &ReplayInput{Head: head, Record: raw, Replay: replay, Witness: witness}

	if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
		if _, in.Header, err = n.installedExecutionHeader(head); err != nil {
			return nil, err
		}
		// The installed block must keep its hash-to-number row. Without it the
		// requests cannot be located, which is missing history.
		if err := storage.NewExecution(n.el, n.cl).RequireReverseIndex(head.ExecutionHash); err != nil {
			return nil, missingHistory(err, "execution block number", height)
		}
		if in.Requests, err = n.ExecutionRequests(head.ExecutionHash); err != nil {
			kind := "execution requests"
			if errors.Is(err, storage.ErrMissingCanonicalHash) {
				kind = "execution canonical hash"
			}
			return nil, missingHistory(err, kind, height)
		}
		if err = consensus.CheckRequests(in.Header, in.Requests); err != nil {
			return nil, err
		}
	}

	// The replay of such a height executes the candidate, so its opening is
	// required. It is kept with the Witness, which was found above.
	if consensus.ReplaysCandidate(&r) {
		opening, err := n.candidateOpening(height)
		if err != nil {
			return nil, err
		}
		if opening == nil {
			return nil, &execution.MissingHistory{Kind: "candidate opening", Unit: "H", Height: height}
		}
		in.CandidateHeader, in.Requests = opening.Header, opening.Requests
	}

	// A header without requests commits to none, which is not a missing list.
	if in.Requests == nil && (in.Header != nil || in.CandidateHeader != nil) {
		in.Requests = [][]byte{}
	}

	if err = n.readSource(in, &r); err != nil {
		return nil, err
	}

	return in, nil
}

// readSource fills the L1 source of a replay input: the source installed at
// its head, and the History of the source its record plans.
func (n *View) readSource(in *ReplayInput, r *protocol.ReplayRecord) (err error) {
	height := in.Head.H

	if in.History, err = storage.ReadArchiveSource(n.cl, height); err != nil {
		return missingHistory(err, "archived source", height)
	}
	if in.Published, in.AnchorInput, err = n.sourceAt(in.Head); err != nil {
		return missingHistory(err, "source input", height)
	}

	// A record that plans a source other than the installed one was archived
	// with that source's History, which a NORMAL has not yet consumed.
	pending := r.BuildContext().PublicationPlan != in.Published.AnchorRoot
	if pending {
		in.PendingHistory = in.History
	}
	if in.History != nil {
		return nil
	}
	if pending {
		return &execution.MissingHistory{Kind: "pending source history", Unit: "H", Height: height}
	}

	// A NORMAL publishes the source its record plans, so the source
	// installed at this height does not show whether the record is an
	// UPDATE. The one its parent published does.
	parent, err := n.InstalledPublication(height - 1)
	if err != nil {
		return missingHistory(err, "parent publication", height-1)
	}
	if consensus.PlansUpdate(r, parent) {
		return &execution.MissingHistory{Kind: "UPDATE history", Unit: "H", Height: height}
	}

	return nil
}

// ReplayParent opens, in the state of an installed height, what a replay
// resumed after that height authenticates and the Witness of the next height
// need not open.
type ReplayParent struct {
	// Header is the SSZ result header of the height.
	Header []byte

	// ExecutionHeader is the RLP of the execution header the height's head
	// names: its own block for a NORMAL, else the last block before it. The
	// result header commits to its hash but not to its number or state root.
	ExecutionHeader []byte

	// SourceFrontier is the RLP state.Frontier of the published L1 source
	// leaf against the height's consensus root.
	SourceFrontier []byte

	// OriginNodes are the trie nodes of L1Origin's account, and of its header
	// slot and latest record, against the height's execution root.
	OriginNodes [][]byte
}

// ReplayParent needs the native and execution state of the height, which a
// node that pruned them reports as unavailable history.
func (n *View) ReplayParent(ctx context.Context, height uint64) (*ReplayParent, error) {
	if err := n.checkReplayHeight(height); err != nil {
		return nil, err
	}
	record, err := n.InstalledReplay(height)
	if err != nil {
		return nil, missingHistory(err, "replay record", height)
	}
	head, native, err := n.NativeStateAt(height)
	if err != nil {
		// For a past height InstalledHeadAt reads the replay record, which was
		// found above, and then the block commit.
		return nil, missingHistory(err, "header commit", height)
	}
	frontier, err := n.sourceFrontier(ctx, head, native)
	if errors.Is(err, storage.ErrSignedRecordUnavailable) {
		// The ledger replay that reaches head may need the signed record of an
		// earlier height, which the error does not name. The parent's own
		// height is the one whose replay is incomplete.
		return nil, &execution.MissingHistory{Kind: "signed record", Unit: "H", Height: height}
	}
	if errors.Is(err, database.ErrStateUnavailable) {
		// The ledger replay executes earlier heights on their execution
		// states, and the error does not name the one that is gone.
		return nil, &execution.MissingHistory{Kind: "execution state", Unit: "H", Height: height}
	}
	if err != nil {
		return nil, missingHistory(err, "replayed ledger", head.H)
	}
	out := new(ReplayParent)
	if out.SourceFrontier, err = rlp.EncodeToBytes(frontier); err != nil {
		return nil, err
	}
	if out.Header, err = protocol.MarshalSSZ(&record.Header); err != nil {
		return nil, err
	}
	block, raw, err := n.installedExecutionHeader(head)
	if err != nil {
		return nil, err
	}
	if block.Root != head.ExecutionRoot {
		return nil, errors.New("installed execution header differs from the head")
	}
	out.ExecutionHeader = raw
	db, err := n.StateAtContext(ctx, block.Root, block.Number)
	if err != nil {
		// A pruned execution state fails to open with no typed error.
		if errors.Is(err, database.ErrStateUnavailable) {
			return nil, &execution.MissingHistory{Kind: "execution state", Unit: "H", Height: height}
		}
		return nil, err
	}
	if out.OriginNodes, err = originNodesAt(ctx, db, block.Root, height); err != nil {
		return nil, err
	}

	return out, nil
}

// installedExecutionHeader reads the execution header a published head names
// and the RLP it is stored as. A header whose row is gone is unavailable
// history. A stored header that is not the block's and a failing database are
// their own errors, so that a client does not take a storage fault for pruning.
func (n *View) installedExecutionHeader(head protocol.Head) (*types.Header, []byte, error) {
	h, raw, err := storage.RequireExecutionHeader(n.el, head.ExecutionHash, head.E)
	if errors.Is(err, storage.ErrMissingRow) {
		return nil, nil, storage.ErrInstalledHeaderUnavailable
	}

	return h, raw, err
}

// PublishedOpening binds the one private Batch input to its exact installed parent.
func (n *View) PublishedOpening(ctx context.Context, parent protocol.Head) (genesis.PublishedOpening, error) {
	var zero genesis.PublishedOpening
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	publication, err := n.InstalledPublication(parent.H)
	if err != nil {
		return zero, err
	}
	if publication == nil || publication.Head != parent {
		return zero, errors.New("unmatched Published opening parent")
	}
	native, err := n.backend.NativeAtHead(parent)
	if err != nil {
		return zero, err
	}
	frontier, err := n.sourceFrontier(ctx, parent, native)
	if err != nil {
		return zero, err
	}
	network := n.image.NetworkInstanceID()
	tree, err := state.OpenFrontier(protocol.NetworkInstanceID(network), state.ConsensusStateRoot(parent.ConsensusRoot), frontier)
	if err != nil {
		return zero, err
	}
	return genesis.PublishedProof(&tree, network, publication.AnchorRoot)
}

// sourceFrontier opens the published L1 source leaf under the height's
// consensus root. A stored state opens it only if this node stored it so;
// otherwise the ledger replay rebuilds the tree.
func (n *View) sourceFrontier(ctx context.Context, head protocol.Head, native state.BidState) (state.Frontier, error) {
	network := protocol.NetworkInstanceID(n.image.NetworkInstanceID())
	opens := func(f state.Frontier) bool {
		_, err := state.OpenFrontier(network, state.ConsensusStateRoot(head.ConsensusRoot), f)
		return err == nil && len(f.Leaves) == 1
	}
	frontier := native.Tree.OpenTyped(genesis.SourceAnchorNamespace, nil)
	if opens(frontier) {
		return frontier, nil
	}
	if n.native == nil {
		// A read-only Builder has no live ledger or execution trie.
		return state.Frontier{}, errors.New("parent Published opening unavailable in retained native snapshot, use an Archive")
	}
	_, native, err := n.LedgerStateAt(ctx, head.H)
	if err != nil {
		return state.Frontier{}, err
	}
	if frontier = native.Tree.OpenTyped(genesis.SourceAnchorNamespace, nil); !opens(frontier) {
		return state.Frontier{}, errors.New("published source leaf does not open under the consensus root")
	}
	return frontier, nil
}

// candidateOpening returns the opening of the rejected candidate kept with
// the Witness of height, after checking that its header commits to its
// execution requests. It is nil when the height has no opening.
func (n *View) candidateOpening(height uint64) (*consensus.CandidateOpening, error) {
	raw, err := storage.ReadCandidateOpening(n.cl, height)
	if raw == nil || err != nil {
		return nil, err
	}
	opening := new(consensus.CandidateOpening)
	if err := rlp.DecodeBytes(raw, opening); err != nil {
		return nil, err
	}
	if err := opening.Check(); err != nil {
		return nil, err
	}

	return opening, nil
}

// The storage of L1Origin after its header slot: the Ethereum network
// identity, then the records, each of originRecordSlots slots.
const (
	originIdentitySlot = 1
	originRecordsSlot  = 2
	originRecordSlots  = 4
)

// missingState reports a trie node the L1Origin proof of height needs and the
// execution state no longer holds as missing history. geth reports an absent
// node and a failed read of one with the same error: the node is absent when
// the error has no cause, or when its cause is a state that is not available,
// which is also how the state reader reports a node whose row is gone. A
// failed read, like any other error, is its own.
func missingState(err error, height uint64) error {
	node, ok := errors.AsType[*trie.MissingNodeError](err)
	if !ok {
		return err
	}
	if cause := node.Unwrap(); cause != nil && !errors.Is(cause, database.ErrStateUnavailable) {
		return err
	}

	return &execution.MissingHistory{Kind: "execution state", Unit: "H", Height: height}
}

// originNodesAt is originNodes for the state of a height. The state keeps a
// failed read to itself and answers with an empty value, so its error is read
// too. A node the state no longer holds is missing history either way.
func originNodesAt(ctx context.Context, db *elstate.StateDB, root common.Hash, height uint64) ([][]byte, error) {
	nodes, err := originNodes(ctx, db, root)
	if err == nil {
		err = db.Error()
	}
	if err != nil {
		return nil, missingState(err, height)
	}

	return nodes, nil
}

// originNodes proves the L1Origin account, its header slot, its network
// identity and its latest record under an execution state root, without
// repeating a trie node.
func originNodes(ctx context.Context, db *elstate.StateDB, root common.Hash) ([][]byte, error) {
	var out [][]byte
	var err error
	origin := genesis.OriginAddress()
	seen := map[string]struct{}{}
	prove := func(t interface {
		Prove([]byte, ethdb.KeyValueWriter) error
	}, key []byte) error {
		var nodes trienode.ProofList
		if err := t.Prove(crypto.Keccak256(key), &nodes); err != nil {
			return err
		}

		for _, node := range nodes {
			if _, ok := seen[string(node)]; !ok {
				seen[string(node)] = struct{}{}
				out = append(out, node)
			}
		}

		return nil
	}
	accounts, err := db.Database().OpenTrie(root)
	if err != nil {
		return nil, err
	}
	if err = prove(accounts, origin[:]); err != nil {
		return nil, err
	}
	storageTrie, err := db.Database().OpenStorageTrie(root, origin, db.GetStorageRoot(origin), nil)
	if err != nil {
		return nil, err
	}

	// L1Origin: slot 0 holds latestSequence in its low 8 bytes and slot 1 the
	// Ethereum network identity; records is the array from slot 2 on, of
	// four-slot records at sequence % CAPACITY.
	var header common.Hash
	latest := db.GetState(origin, header).Big().Uint64() % genesis.OriginCapacity()
	slots := []common.Hash{header, common.BigToHash(big.NewInt(originIdentitySlot))}
	for i := range uint64(originRecordSlots) {
		slots = append(slots, common.BigToHash(new(big.Int).SetUint64(originRecordsSlot+originRecordSlots*latest+i)))
	}

	for _, slot := range slots {
		if err = context.Cause(ctx); err != nil {
			return nil, err
		}
		if err = prove(storageTrie, slot[:]); err != nil {
			return nil, err
		}
	}

	return out, nil
}

// ReplayWitnessPart returns Witness bytes [offset, offset+size) of an installed height.
// The range must lie within one stored segment.
func (n *View) ReplayWitnessPart(ctx context.Context, height, offset, size uint64) ([]byte, error) {
	if err := n.checkReplayHeight(height); err != nil {
		return nil, err
	}
	index, single, err := n.witnessRows(ctx, height)
	if err != nil {
		return nil, err
	}
	segment, start, row := uint64(0), offset, single

	if index.Length != 0 {
		if offset >= index.Length {
			return nil, ErrWitnessPartSpan
		}
		segment, start = offset/storage.WitnessSegmentBytes, offset%storage.WitnessSegmentBytes
		if row, err = storage.ReadWitnessPart(n.cl, height, segment); err != nil {
			return nil, missingHistory(err, "witness segment", height)
		}
		want, err := index.SizeAt(segment)
		if err != nil {
			return nil, err
		}
		if uint64(len(row)) != want {
			return nil, errors.New("incomplete stored witness")
		}
	}

	if start >= uint64(len(row)) || size == 0 {
		return nil, ErrWitnessPartSpan
	}
	return row[start:min(start+size, uint64(len(row)))], nil
}

func (n *View) checkReplayHeight(height uint64) error {
	if height == 0 {
		return ErrNoReplayInput
	}
	if height > n.head.H {
		return ErrUnpublished
	}
	if first := n.FirstRecord(); first == 0 || height < first {
		return execution.HistoryUnavailable("replay input", "H", n.historyBase.H+1)
	}
	return nil
}

// replayWitness reads the segment index or, for a single row, hashes it.
func (n *View) replayWitness(ctx context.Context, height uint64) (ReplayWitness, error) {
	index, single, err := n.witnessRows(ctx, height)
	if err != nil || index.Length != 0 {
		return ReplayWitness{index.Length, index.Hash}, err
	}
	return ReplayWitness{uint64(len(single)), crypto.Keccak256Hash(single)}, nil
}

// witnessRows returns the segment index of a segmented Witness, else its single row.
func (n *View) witnessRows(ctx context.Context, height uint64) (storage.WitnessIndex, []byte, error) {
	if err := context.Cause(ctx); err != nil {
		return storage.WitnessIndex{}, nil, err
	}
	index, err := storage.ReadWitnessIndex(n.cl, height)
	if err != nil || index.Length != 0 {
		return index, nil, err
	}
	available, err := n.cl.Has(storage.WitnessKey(height))
	if err != nil {
		return index, nil, err
	}

	if !available {
		through, err := n.backend.WitnessPrunedThrough()
		if err != nil {
			return index, nil, err
		}
		if height <= through {
			return index, nil, execution.HistoryUnavailable("execution witness", "H", through+1)
		}
		return index, nil, &execution.MissingHistory{Kind: "execution witness", Unit: "H", Height: height}
	}

	raw, err := storage.ReadWitnessPart(n.cl, height, 0)
	if err != nil {
		return index, nil, missingHistory(err, "execution witness", height)
	}
	if len(raw) == 0 {
		return index, nil, &execution.MissingHistory{Kind: "execution witness", Unit: "H", Height: height}
	}
	// A row of one segment is the whole Witness or the first segment of a
	// longer one whose index is gone. Only a row that holds the whole RLP
	// list is the Witness.
	_, rest, err := rlp.SplitList(raw)
	if errors.Is(err, rlp.ErrValueTooLarge) || errors.Is(err, io.ErrUnexpectedEOF) {
		return index, nil, &execution.MissingHistory{Kind: "execution witness", Unit: "H", Height: height}
	}
	if err != nil {
		return index, nil, err
	}
	if len(rest) != 0 {
		return index, nil, errors.New("stored witness has trailing bytes")
	}
	return index, raw, nil
}
