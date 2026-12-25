package chainview

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie/trienode"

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
	// Heights installed before the node kept it have none.
	CandidateHeader []byte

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
		return nil, err
	}
	r, err := n.InstalledReplay(height)
	if err != nil {
		return nil, err
	}
	replay, err := protocol.MarshalSSZ(&r)
	if err != nil {
		return nil, err
	}
	head, err := n.InstalledHeadAt(height)
	if err != nil {
		return nil, err
	}
	witness, err := n.replayWitness(ctx, height)
	if err != nil {
		return nil, err
	}
	in := &ReplayInput{Head: head, Record: raw, Replay: replay, Witness: witness}

	if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
		in.Header = rawdb.ReadHeaderRLP(n.el, head.ExecutionHash, head.E)
		if len(in.Header) == 0 {
			return nil, errors.New("missing installed execution header")
		}
	}

	if rejectedAfterExecution(&r) {
		if in.CandidateHeader, err = storage.ReadCandidateHeader(n.cl, height); err != nil {
			return nil, err
		}
	}

	if in.History, err = storage.ReadArchiveSource(n.cl, height); err != nil {
		return nil, err
	}
	if in.Published, in.AnchorInput, err = n.installedSource(height); err != nil {
		return nil, err
	}

	// A record only plans a source other than the installed one when it was
	// archived with that source's History, which a NORMAL has not yet consumed.
	if r.BuildContext().PublicationPlan != in.Published.AnchorRoot {
		if in.History == nil {
			return nil, errors.New("missing pending source history")
		}
		in.PendingHistory = in.History
	}

	return in, nil
}

// rejectedAfterExecution reports whether the height rejected a candidate it
// had to execute first: for its execution hash or for its block size.
func rejectedAfterExecution(r *protocol.ReplayRecord) bool {
	if protocol.CommitResult(r.Header.Kind) != protocol.InvalidPayload {
		return false
	}

	switch r.Decision().Predicate {
	case protocol.InvalidExecutionHashPredicate, protocol.InvalidExecutionBlockSizePredicate:
		return true
	}
	return false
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
	head, native, err := n.NativeStateAt(height)
	if err != nil {
		return nil, err
	}
	frontier, err := n.sourceFrontier(ctx, head, native)
	if err != nil {
		return nil, err
	}
	out := new(ReplayParent)
	if out.SourceFrontier, err = rlp.EncodeToBytes(frontier); err != nil {
		return nil, err
	}
	record, err := n.InstalledReplay(height)
	if err != nil {
		return nil, err
	}
	if out.Header, err = protocol.MarshalSSZ(&record.Header); err != nil {
		return nil, err
	}
	block := n.GetHeader(head.ExecutionHash, head.E)
	if block == nil || block.Root != head.ExecutionRoot {
		return nil, errors.New("missing installed execution header")
	}
	if out.ExecutionHeader = rawdb.ReadHeaderRLP(n.el, head.ExecutionHash, head.E); len(out.ExecutionHeader) == 0 {
		return nil, errors.New("missing installed execution header")
	}
	db, err := n.StateAt(block.Root, block.Number, block.Time)
	if err != nil {
		return nil, err
	}
	if out.OriginNodes, err = originNodes(ctx, db, block.Root); err != nil {
		return nil, err
	}
	return out, db.Error()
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
	_, native, err := n.LedgerStateAt(ctx, head.H)
	if err != nil {
		return state.Frontier{}, err
	}
	if frontier = native.Tree.OpenTyped(genesis.SourceAnchorNamespace, nil); !opens(frontier) {
		return state.Frontier{}, errors.New("published source leaf does not open under the consensus root")
	}
	return frontier, nil
}

// originNodes proves the L1Origin account, its header slot and its latest
// record under an execution state root, without repeating a trie node.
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

	// L1Origin: slot 0 packs latestSequence in its low 8 bytes; records is
	// the mapping at slot 1 of five-slot records, keyed by sequence % CAPACITY.
	var header common.Hash
	latest := db.GetState(origin, header).Big().Uint64() % genesis.OriginCapacity()
	base := crypto.Keccak256Hash(common.BigToHash(new(big.Int).SetUint64(latest)).Bytes(), common.BigToHash(big.NewInt(1)).Bytes()).Big()
	slots := []common.Hash{header}
	for i := range int64(5) {
		slots = append(slots, common.BigToHash(new(big.Int).Add(base, big.NewInt(i))))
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
			return nil, err
		}
		if want, err := index.SizeAt(segment); err != nil || uint64(len(row)) != want {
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
		if err == nil && height <= through {
			return index, nil, execution.HistoryUnavailable("execution witness", "H", through+1)
		}
		return index, nil, &execution.MissingHistory{Kind: "execution witness", Unit: "H", Height: height}
	}

	raw, err := storage.ReadWitnessPart(n.cl, height, 0)
	if err == nil && len(raw) == 0 {
		err = errors.New("empty stored witness")
	}
	return index, raw, err
}
