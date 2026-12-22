package l1sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

// SettlementPublication is one accepted range of the settlement contract: the
// Accepted endpoint it recorded and the ordered Batches it settled. The
// contract records an endpoint only at the end of the last Batch, so the
// endpoint belongs to the settlement and not to any one Batch: a replay
// compares its installed head and Outbox with Accepted only after it has
// replayed every Batch in order.
type SettlementPublication struct {
	// AcceptedID identifies the Accepted record at Accepted.H.
	AcceptedID common.Hash
	// Accepted is the authenticated post-state. Its BatchCommitment is the settlement's
	// commitment to the ordered Batch IDs. It names no archived Batch, also
	// when the settlement has one.
	Accepted checkpoint.VerifiedAccepted
	// Batches are the settled Batches in replay order. They are contiguous from
	// the previous Accepted endpoint to Accepted.H and never empty.
	Batches   []BatchPublication
	finalized bool
}

// BatchPublication is one registered and completely published Batch of a
// settlement. BatchID is the Manifest's own ID, under which its Blobs are
// archived.
type BatchPublication struct {
	BatchID             common.Hash
	Manifest            da.BatchManifest
	BlobVersionedHashes []common.Hash
	BeaconBlobs         [][]BeaconBlobLocation `json:"-"`
}

// BeaconBlobLocation identifies an authenticated transaction Blob by its
// execution payload timestamp and its index in the block's Blob list.
type BeaconBlobLocation struct {
	Timestamp uint64
	Index     int
}

type publicationCarrier struct {
	Hashes   []common.Hash
	Location BeaconBlobLocation
}

// Finalized reports whether the complete finalized publication check succeeded.
func (s SettlementPublication) Finalized() bool { return s.finalized }

type publicationAnchor struct {
	ConsensusHeight                        uint64
	ConsensusBlockID, ConsensusStateRoot   common.Hash
	ExecutionHeight                        uint64
	ExecutionBlockHash, ExecutionStateRoot common.Hash
	Outbox                                 protocol.OutboxCheckpoint
}

func (a publicationAnchor) anchor() protocol.StateAnchor {
	return protocol.StateAnchor{Outbox: a.Outbox, BlockAnchor: protocol.BlockAnchor{H: a.ConsensusHeight, E: a.ExecutionHeight, BlockID: a.ConsensusBlockID, ConsensusRoot: a.ConsensusStateRoot, ExecutionHash: a.ExecutionBlockHash, ExecutionRoot: a.ExecutionStateRoot}}
}

type publicationIndex struct {
	Finality                 l1source.Evidence
	RegisteredID, AcceptedID common.Hash
	Registration             checkpoint.Registration
	Registry                 checkpoint.RegistryOpening
	Target                   checkpoint.AcceptedEvidence
	Ranges                   []publicationRange
}

// publicationRange is the archived L1 evidence of one settlement: its
// RangeAccepted event and, for each settled Batch in order, the registration
// and the publications that cover it.
type publicationRange struct {
	Accept  types.Log
	Batches []publicationMember
}

type publicationMember struct {
	Register types.Log
	Blobs    []types.Log
}

// logs lists every event the range relies on. Each of them must be
// authenticated against its execution block.
func (entry publicationRange) logs() []types.Log {
	logs := []types.Log{entry.Accept}
	for _, member := range entry.Batches {
		logs = append(logs, member.Register)
		logs = append(logs, member.Blobs...)
	}
	return logs
}

type publicationBlock struct {
	Transactions []*types.Transaction
	Receipts     []*types.Receipt
	Proxy        checkpoint.AccountOpening
}

// The publication verifier also runs in installed binaries without Foundry artifacts.
var rangeAcceptedEvent = func() abi.Event {
	anchor, err := abi.NewType("tuple", "", []abi.ArgumentMarshaling{
		{Name: "consensusHeight", Type: "uint64"}, {Name: "consensusBlockID", Type: "bytes32"},
		{Name: "consensusStateRoot", Type: "bytes32"}, {Name: "executionHeight", Type: "uint64"},
		{Name: "executionBlockHash", Type: "bytes32"}, {Name: "executionStateRoot", Type: "bytes32"},
		{Name: "outbox", Type: "tuple", Components: []abi.ArgumentMarshaling{
			{Name: "present", Type: "bool"}, {Name: "identity", Type: "bytes32"},
			{Name: "root", Type: "bytes32"}, {Name: "count", Type: "uint64"},
		}},
	})
	if err != nil {
		panic(err)
	}
	args := abiArgs("bytes32", "bytes32", "uint64", "uint64")
	args[2].Name, args[3].Name = "start", "end"
	args[0].Name, args[0].Indexed = "acceptedID", true
	args[1].Name, args[1].Indexed = "batchCommitment", true
	batches := abiArgs("bytes32[]")[0]
	batches.Name = "batches"
	args = append(args, abi.Argument{Name: "parent", Type: anchor}, abi.Argument{Name: "post", Type: anchor})
	config := abiArgs("bytes32")[0]
	config.Name = "proofConfigHash"
	args = append(args, config, batches)
	return abi.NewEvent("RangeAccepted", "RangeAccepted", false, args)
}()

func unpackRangeAccepted(event abi.Event, log types.Log) ([]any, error) {
	if len(log.Topics) != 3 || log.Topics[0] != event.ID {
		return nil, errors.New("invalid RangeAccepted topics")
	}
	// Non-indexed ABI head: two heights, two 10-word StateAnchors, P and
	// the offset of batches. Its tail contains a length and up to 64 IDs.
	const headWords = 24
	if len(log.Data) > (headWords+1+da.MaxSettlementBatches)*common.HashLength {
		return nil, errors.New("oversized RangeAccepted event")
	}
	args, err := event.Inputs.NonIndexed().Unpack(log.Data)
	if err != nil {
		return nil, err
	}
	if len(log.Data) != (headWords+1+len(args[5].([][32]byte)))*common.HashLength {
		return nil, errors.New("non-canonical RangeAccepted array length")
	}
	return args, nil
}

func acceptedRange(event abi.Event, log types.Log) (start, end uint64, parent, post publicationAnchor, proofConfigHash common.Hash, err error) {
	args, err := unpackRangeAccepted(event, log)
	if err != nil {
		return
	}
	start, end = args[0].(uint64), args[1].(uint64)
	parent = *abi.ConvertType(args[2], new(publicationAnchor)).(*publicationAnchor)
	post = *abi.ConvertType(args[3], new(publicationAnchor)).(*publicationAnchor)
	proofConfigHash = args[4].([32]byte)
	if start == 0 || start-1 != parent.ConsensusHeight || post.ConsensusHeight != end || start > end {
		err = errors.New("invalid RangeAccepted endpoints")
	}
	return
}

// acceptedBatches returns the Batch IDs a RangeAccepted event names, in the
// order of the settlement. A caller that has not authenticated the log checks
// them against the commitment of the Accepted record.
func acceptedBatches(event abi.Event, log types.Log) ([]common.Hash, error) {
	args, err := unpackRangeAccepted(event, log)
	if err != nil {
		return nil, err
	}
	list := args[5].([][32]byte)
	ids := make([]common.Hash, len(list))
	for i, id := range list {
		ids[i] = id
	}
	return ids, nil
}

func (index publicationIndex) verify(auth l1source.Authority, r route) (l1source.Anchor, checkpoint.VerifiedAccepted, error) {
	final, err := l1source.Authenticate(auth, index.Finality)
	if err != nil {
		return final, checkpoint.VerifiedAccepted{}, err
	}
	if final.Number < r.FromBlock {
		return final, checkpoint.VerifiedAccepted{}, errors.New("registration predates deployment")
	}
	anchor, err := r.verifyRegistration(final.State, index.RegisteredID, index.Registry, index.Registration)
	if err != nil {
		return final, checkpoint.VerifiedAccepted{}, err
	}
	target, err := anchor.VerifyAccepted(r.AcceptedRoute, index.AcceptedID, index.Target)
	return final, target, err
}

func earlierLog(a, b types.Log) bool {
	return a.BlockNumber < b.BlockNumber || a.BlockNumber == b.BlockNumber && (a.TxIndex < b.TxIndex || a.TxIndex == b.TxIndex && a.Index < b.Index)
}

func evidenceWrite(dir, file string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, file), raw, 0600)
}

func CollectPublications(ctx context.Context, image *genesis.Image, routeFile, references, registeredFile, acceptedFile, dir string, registered, accepted common.Hash) error {
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return fmt.Errorf("publication evidence destination exists: %s", dir)
		}
		return err
	}
	r, err := readRoute(routeFile, image)
	if err != nil {
		return err
	}
	el, history, final, err := publicationReferences(ctx, image.SourceAuthority(), references)
	if err != nil {
		return err
	}
	defer el.Close()
	if final.Number < r.FromBlock {
		return errors.New("finalized execution predates settlement deployment")
	}
	index := publicationIndex{Finality: history.Evidence, RegisteredID: registered, AcceptedID: accepted}
	index.Registration, err = jsonfile.Read[checkpoint.Registration](registeredFile)
	if err != nil {
		return err
	}
	index.Target, err = jsonfile.Read[checkpoint.AcceptedEvidence](acceptedFile)
	if err != nil {
		return err
	}
	index.Registry, err = registryProof(ctx, el.Client(), final.Execution, r.RegistryRoute, checkpoint.RegistrationSlot(registered))
	if err != nil {
		return err
	}
	_, target, err := index.verify(image.SourceAuthority(), r)
	if err != nil {
		return err
	}
	index.Ranges, err = collectPublicationRanges(ctx, el, rangeAcceptedEvent, r, final.Number, target.H)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(filepath.Dir(dir), ".publications-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	if err := archivePublicationBlocks(ctx, el, r, work, final, index.Ranges); err != nil {
		return err
	}
	if err := evidenceWrite(work, "publications.json", index); err != nil {
		return err
	}
	if _, err := VerifyPublications(ctx, image, routeFile, work, target.H, accepted); err != nil {
		return err
	}
	return os.Rename(work, dir)
}

func publicationReferences(ctx context.Context, authority l1source.Authority, references string) (*ethclient.Client, *l1source.History, l1source.Anchor, error) {
	var final l1source.Anchor
	ref, independent, err := l1source.ReadReferences(references)
	if err != nil {
		return nil, nil, final, err
	}
	history, final, err := referenceFinality(ctx, authority, ref, independent)
	if err != nil {
		return nil, nil, final, err
	}
	el, err := independent.OpenExecution(ctx)
	if err != nil {
		return nil, nil, final, err
	}

	second, err := ref.OpenExecution(ctx)
	if err != nil {
		el.Close()
		return nil, nil, final, err
	}
	defer second.Close()
	match, err := canonicalOn(ctx, l1Point{final.Number, final.Execution}, el, second)
	if err != nil || !match {
		el.Close()
		return nil, nil, final, errors.Join(err, l1source.ErrReferencePending)
	}
	return el, history, final, nil
}

// Both callers check that the selected finalized anchor is canonical on both
// execution references before they use it.
func referenceFinality(ctx context.Context, authority l1source.Authority, primary, independent l1source.Reference) (*l1source.History, l1source.Anchor, error) {
	history, final, err := primary.FinalizedEvidence(ctx, authority)
	if err != nil {
		return nil, final, err
	}
	otherHistory, other, err := independent.FinalizedEvidence(ctx, authority)
	if err != nil {
		return nil, final, err
	}
	order, err := other.CompareFinalized(final)
	if err != nil {
		return nil, final, err
	}
	if order < 0 {
		return otherHistory, other, nil
	}
	return history, final, nil
}

type publicationLogs struct {
	byEnd        map[uint64]types.Log
	registration map[common.Hash]types.Log
	publications map[common.Hash][]types.Log
}

func newPublicationLogs() publicationLogs {
	return publicationLogs{make(map[uint64]types.Log), make(map[common.Hash]types.Log), make(map[common.Hash][]types.Log)}
}

func readPublicationLogs(ctx context.Context, el *ethclient.Client, event abi.Event, r route, through uint64) (publicationLogs, error) {
	index := newPublicationLogs()
	for first := r.FromBlock; first <= through; {
		last := first + min(LogWindow-1, through-first)
		query := ethereum.FilterQuery{FromBlock: new(big.Int).SetUint64(first), ToBlock: new(big.Int).SetUint64(last), Addresses: []common.Address{r.Address}, Topics: [][]common.Hash{{event.ID, batchRegistered, daPublished}}}
		var logs []types.Log
		err := l1source.Request(ctx, func(ctx context.Context) error {
			var err error
			logs, err = el.FilterLogs(ctx, query)
			return err
		})
		if err != nil {
			return index, err
		}
		if err := index.add(logs, event, r.Address, first, last); err != nil {
			return index, err
		}

		if last == through {
			break
		}
		first = last + 1
	}
	return index, nil
}

func (index publicationLogs) add(logs []types.Log, event abi.Event, address common.Address, first, last uint64) error {
	for _, log := range logs {

		if log.Removed || log.Address != address || len(log.Topics) < 2 || log.BlockNumber < first || log.BlockNumber > last {
			return errors.New("invalid settlement log response")
		}
		switch log.Topics[0] {
		case event.ID:
			_, end, _, _, _, err := acceptedRange(event, log)
			if err != nil {
				return err
			}
			if _, found := index.byEnd[end]; found {
				return errors.New("duplicate Accepted endpoint in L1 log response")
			}
			index.byEnd[end] = log
		case batchRegistered:
			index.registration[log.Topics[1]] = log
		case daPublished:
			index.publications[log.Topics[1]] = append(index.publications[log.Topics[1]], log)
		}
	}
	return nil
}

func collectPublicationRanges(ctx context.Context, el *ethclient.Client, event abi.Event, r route, through, target uint64) ([]publicationRange, error) {
	logs, err := readPublicationLogs(ctx, el, event, r, through)
	if err != nil {
		return nil, err
	}
	return logs.ranges(event, r, target)
}

// ranges walks the Accepted history back from target and attaches to every
// acceptance the registration and covering publications of each Batch it
// settled. The result is evidence to verify, not a verdict: both callers pass
// it to verifyPublicationRanges after authenticating every log it names.
func (logs publicationLogs) ranges(event abi.Event, r route, target uint64) ([]publicationRange, error) {
	var ranges []publicationRange
	for end := target; end != 0; {
		a, ok := logs.byEnd[end]
		if !ok {
			return nil, fmt.Errorf("missing RangeAccepted at H%d", end)
		}
		start, _, _, _, _, err := acceptedRange(event, a)
		if err != nil {
			return nil, err
		}
		members, err := logs.settledBatches(event, r, a, end)
		if err != nil {
			return nil, err
		}
		entry := publicationRange{Accept: a}
		for _, member := range members {
			selected, err := member.selectPublications(member.log, a, logs.publications[member.id])
			if err != nil {
				return nil, err
			}
			entry.Batches = append(entry.Batches, publicationMember{Register: member.log, Blobs: selected})
		}
		ranges = append(ranges, entry)
		end = start - 1
	}
	slices.Reverse(ranges)
	return ranges, nil
}

// registeredBatch is a registered Manifest together with its registration log.
type registeredBatch struct {
	*batch
	log types.Log
}

// settledBatches returns the registered Batches one acceptance settled, in
// the order its RangeAccepted event names them. The commitment does not name
// a Batch, so the IDs come from the event. The event is not authenticated
// here: verifyPublicationRanges requires the IDs to have its commitment,
// which only that list has.
func (logs publicationLogs) settledBatches(event abi.Event, r route, accept types.Log, end uint64) ([]registeredBatch, error) {
	ids, err := acceptedBatches(event, accept)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no Batch named by the range accepted at H%d", end)
	}
	members := make([]registeredBatch, 0, len(ids))
	for _, id := range ids {
		log, ok := logs.registration[id]
		if !ok {
			return nil, fmt.Errorf("missing registration for Batch %s accepted at H%d", id, end)
		}
		b, err := parseRegistered(log, r)
		if err != nil {
			return nil, err
		}
		members = append(members, registeredBatch{b, log})
	}
	return members, nil
}

func (b *batch) selectPublications(registration, acceptance types.Log, logs []types.Log) ([]types.Log, error) {
	covered := make([]bool, b.manifest.BlobCount())
	remaining := len(covered)
	var selected []types.Log
	for _, log := range logs {
		if !earlierLog(registration, log) || !earlierLog(log, acceptance) {
			continue
		}
		offset, count, err := b.publicationSlice(log)
		if err != nil {
			return nil, err
		}
		selected = append(selected, log)
		for pos := offset; pos < offset+count; pos++ {
			if !covered[pos] {
				covered[pos] = true
				remaining--
			}
		}
	}
	if remaining == 0 {
		return selected, nil
	}
	return nil, fmt.Errorf("incomplete publication coverage for Batch %s", b.id)
}

func archivePublicationBlocks(ctx context.Context, el *ethclient.Client, r route, work string, final l1source.Anchor, ranges []publicationRange) error {
	reader := l1LogReader{el, make(map[common.Hash]executionBlock)}
	blocks := make(map[uint64][]types.Log)
	for _, batch := range ranges {
		for _, log := range batch.logs() {
			blocks[log.BlockNumber] = append(blocks[log.BlockNumber], log)
		}
	}
	expected := final.Execution
	for number := final.Number; number >= r.FromBlock; number-- {
		header, err := l1source.ExecutionHeader(ctx, el, number)
		if err != nil {
			return err
		}
		if header.Hash() != expected {
			return errors.New("L1 changed while collecting publication ancestry")
		}
		expected = header.ParentHash
		if err := evidenceWrite(work, fmt.Sprintf("%d.header.json", number), header); err != nil {
			return err
		}
		logs := blocks[number]
		if len(logs) == 0 {
			continue
		}
		if err := reader.archiveBlock(ctx, r, work, header, logs); err != nil {
			return err
		}

	}
	return nil
}

func (reader l1LogReader) archiveBlock(ctx context.Context, r route, work string, header *types.Header, logs []types.Log) error {
	var err error
	var opened executionBlock
	for _, log := range logs {
		opened, _, err = reader.authenticate(ctx, log)
		if err != nil {
			return err
		}
	}
	proxy, err := r.proof(ctx, reader.el, header.Hash(), checkpoint.AcceptedProofSlots(0))
	if err != nil {
		return err
	}
	block := publicationBlock{opened.block.Transactions(), opened.receipts, proxy}
	if err := evidenceWrite(work, fmt.Sprintf("%d.block.json", header.Number.Uint64()), block); err != nil {
		return err
	}
	delete(reader.blocks, header.Hash())
	return nil
}

func VerifyPublications(ctx context.Context, image *genesis.Image, routeFile, dir string, through uint64, id common.Hash) ([]SettlementPublication, error) {
	return verifyPublishedHistory(ctx, image, routeFile, dir, through, id, true)
}

// VerifyPublicationPrefix authenticates a retained publication index that may
// extend past the requested finalized endpoint.
func VerifyPublicationPrefix(ctx context.Context, image *genesis.Image, routeFile, dir string, through uint64, id common.Hash) ([]SettlementPublication, error) {
	return verifyPublishedHistory(ctx, image, routeFile, dir, through, id, false)
}

func verifyPublishedHistory(ctx context.Context, image *genesis.Image, routeFile, dir string, through uint64, id common.Hash, exactEnd bool) ([]SettlementPublication, error) {
	r, err := readRoute(routeFile, image)
	if err != nil {
		return nil, err
	}
	index, err := jsonfile.Read[publicationIndex](filepath.Join(dir, "publications.json"))
	if err != nil {
		return nil, err
	}
	final, target, err := index.verify(image.SourceAuthority(), r)
	if err != nil {
		return nil, err
	}
	if through == 0 || through > target.H || exactEnd && (target.H != through || id != index.AcceptedID) || final.Number < r.FromBlock {
		return nil, errors.New("publication evidence authenticates a different target")
	}
	carriers, err := verifyPublicationBlocks(ctx, r, dir, final, index.Ranges)
	if err != nil {
		return nil, err
	}
	settlements, err := verifyPublicationRanges(image, rangeAcceptedEvent, r, index.Ranges, carriers, target, index.AcceptedID)
	if err != nil {
		return nil, err
	}
	for i := range settlements {
		settlements[i].finalized = true
		if settlements[i].Accepted.H == through && settlements[i].AcceptedID == id {
			return settlements[:i+1], nil
		}
	}
	return nil, errors.New("requested AcceptedID absent from finalized publication history")
}

func verifyPublicationRanges(image *genesis.Image, event abi.Event, r route, ranges []publicationRange, carriers map[l1Event]publicationCarrier, target checkpoint.VerifiedAccepted, id common.Hash) ([]SettlementPublication, error) {
	gen := chainview.NewRecords(protocol.Head{}, image, nil, nil, common.Hash{}, nil).GenesisHead()
	parent := checkpoint.VerifiedAccepted{StateAnchor: gen.Anchor(protocol.OutboxCheckpoint{})}
	var result []SettlementPublication
	var prior types.Log
	for _, entry := range ranges {
		if prior.BlockNumber != 0 && !earlierLog(prior, entry.Accept) {
			return nil, errors.New("accepted events are out of L1 order")
		}
		prior = entry.Accept
		start, end, before, after, config, err := acceptedRange(event, entry.Accept)
		if err != nil {
			return nil, err
		}
		commitment := entry.Accept.Topics[2]
		if before.anchor() != parent.StateAnchor {
			return nil, fmt.Errorf("discontinuous Accepted history for Batches %s", commitment)
		}
		members, err := entry.settled(r, start, end, before, after)
		if err != nil {
			return nil, err
		}
		manifests := make(da.SettledManifests, len(members))
		for i, b := range members {
			manifests[i] = b.manifest
		}
		if _, err := manifests.Claims(image.Schedule); err != nil {
			return nil, err
		}
		settlement := SettlementPublication{AcceptedID: entry.Accept.Topics[1]}
		for i, b := range members {
			hashes, locations, err := b.verifyPublicationCoverage(entry.Batches[i], entry.Accept, carriers)
			if err != nil {
				return nil, err
			}
			settlement.Batches = append(settlement.Batches, BatchPublication{BatchID: b.id, Manifest: b.manifest, BlobVersionedHashes: hashes, BeaconBlobs: locations})
		}
		// Each authenticated event supplies the proof configuration actually used.
		parent = checkpoint.VerifiedAccepted{StateAnchor: after.anchor(), BatchCommitment: commitment, ProofConfigHash: config}
		if err := parent.CheckID(r.AcceptedRoute, settlement.AcceptedID); err != nil {
			return nil, fmt.Errorf("accepted H%d: %w", parent.H, err)
		}
		settlement.Accepted = parent
		result = append(result, settlement)
	}
	if len(result) == 0 || parent != target || result[len(result)-1].AcceptedID != id {
		return nil, errors.New("archived publication ranges differ from proved Accepted target")
	}
	return result, nil
}

// settled parses the range's registrations and checks that they are exactly
// the Batches the acceptance settled, in order. Every registration precedes
// the acceptance. The first Batch starts at start on the parent anchor's
// block, each next one starts right after the previous one on its last block,
// and the last ends at end on the post anchor's block. Their IDs must have
// the event's Batch commitment: the archived list is untrusted, and the
// commitment is the only thing that binds it to what the contract accepted.
func (entry publicationRange) settled(r route, start, end uint64, before, after publicationAnchor) ([]*batch, error) {
	if len(entry.Batches) == 0 || len(entry.Batches) > da.MaxSettlementBatches {
		return nil, fmt.Errorf("no registered Batch for the range accepted at H%d", end)
	}
	named, err := acceptedBatches(rangeAcceptedEvent, entry.Accept)
	if err != nil || len(named) != len(entry.Batches) {
		return nil, errors.New("registered Batch count differs from RangeAccepted")
	}
	members := make([]*batch, len(entry.Batches))
	ids := make([]common.Hash, len(entry.Batches))
	height, blockID := start, before.ConsensusBlockID
	for i, member := range entry.Batches {
		b, err := parseRegistered(member.Register, r)
		if err != nil {
			return nil, err
		}
		m := b.manifest
		// Only the last Batch may reach end, and it must end there on the post
		// anchor's block. No Batch can then follow one that already ended the
		// range, and none extends past it.
		ends := m.EndHeight < end
		if i == len(entry.Batches)-1 {
			ends = m.EndHeight == end && m.LastBlockID == after.ConsensusBlockID
		}
		if !earlierLog(member.Register, entry.Accept) || m.StartHeight != height || m.ParentBlockID != blockID || !ends {
			return nil, fmt.Errorf("discontinuous Accepted history for Batch %s", b.id)
		}
		members[i], ids[i] = b, b.id
		height, blockID = m.EndHeight+1, m.LastBlockID
	}
	if commitment, ok := da.BatchCommitment(ids); !ok || commitment != entry.Accept.Topics[2] || !slices.Equal(named, ids) {
		return nil, fmt.Errorf("registered Batches differ from the commitment %s accepted at H%d", entry.Accept.Topics[2], end)
	}
	return members, nil
}

func (b *batch) verifyPublicationCoverage(member publicationMember, accept types.Log, carriers map[l1Event]publicationCarrier) ([]common.Hash, [][]BeaconBlobLocation, error) {
	hashes := make([]common.Hash, b.manifest.BlobCount())
	locations := make([][]BeaconBlobLocation, len(hashes))
	for _, log := range member.Blobs {
		offset, count, err := b.publicationSlice(log)
		carrier := carriers[eventPoint(log)]
		part := carrier.Hashes
		if err != nil || !earlierLog(member.Register, log) || !earlierLog(log, accept) || len(part) != count {
			return nil, nil, fmt.Errorf("invalid publication for Batch %s", b.id)
		}
		for i, hash := range part {
			if existing := hashes[offset+i]; existing != (common.Hash{}) && existing != hash {
				return nil, nil, fmt.Errorf("conflicting publication for Batch %s Blob %d", b.id, offset+i)
			}
			hashes[offset+i] = hash
			location := BeaconBlobLocation{carrier.Location.Timestamp, carrier.Location.Index + i}
			if !slices.Contains(locations[offset+i], location) {
				locations[offset+i] = append(locations[offset+i], location)
			}
		}
	}
	return hashes, locations, b.manifest.VerifyBlobHashes(hashes)
}

func verifyPublicationBlocks(ctx context.Context, r route, dir string, final l1source.Anchor, ranges []publicationRange) (map[l1Event]publicationCarrier, error) {
	return verifyPublicationChain(ctx, r, l1Point{final.Number, final.Execution}, ranges,
		func(_ context.Context, number uint64) (*types.Header, error) {
			return jsonfile.Read[*types.Header](filepath.Join(dir, fmt.Sprintf("%d.header.json", number)))
		},
		func(_ context.Context, h *types.Header, logs []types.Log, carriers map[l1Event]publicationCarrier) error {
			data, err := jsonfile.Read[publicationBlock](filepath.Join(dir, fmt.Sprintf("%d.block.json", h.Number.Uint64())))
			if err != nil {
				return err
			}
			block := types.NewBlockWithHeader(h).WithBody(types.Body{Transactions: data.Transactions})
			opened := executionBlock{block, data.Receipts}
			if err := verifyExecutionBlock(h, opened); err != nil {
				return err
			}
			return verifyPublicationBlock(r, h, opened, data.Proxy, logs, carriers)
		},
	)
}

func verifyPublicationChain(ctx context.Context, r route, tip l1Point, ranges []publicationRange,
	headerAt func(context.Context, uint64) (*types.Header, error),
	checkBlock func(context.Context, *types.Header, []types.Log, map[l1Event]publicationCarrier) error,
) (map[l1Event]publicationCarrier, error) {
	events := make(map[uint64][]types.Log)
	for _, entry := range ranges {
		for _, log := range entry.logs() {
			if log.Removed || log.Address != r.Address || len(log.Topics) == 0 || log.BlockNumber < r.FromBlock || log.BlockNumber > tip.Number {
				return nil, errors.New("publication log is outside the approved L1 range")
			}
			events[log.BlockNumber] = append(events[log.BlockNumber], log)
		}
	}
	carriers := make(map[l1Event]publicationCarrier)
	expected := tip.Hash
	for number := tip.Number; number >= r.FromBlock; number-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := headerAt(ctx, number)
		if err != nil {
			return nil, err
		}
		if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != number || h.Hash() != expected {
			return nil, fmt.Errorf("invalid publication execution ancestor at L1 block %d", number)
		}
		expected = h.ParentHash
		if logs := events[number]; len(logs) != 0 {
			if err := checkBlock(ctx, h, logs, carriers); err != nil {
				return nil, err
			}
		}
	}
	return carriers, nil
}

func verifyPublicationBlock(r route, h *types.Header, value executionBlock, proxy checkpoint.AccountOpening, logs []types.Log, carriers map[l1Event]publicationCarrier) error {
	if _, err := checkpoint.VerifyLatestAcceptedAt(h.Root, r.AcceptedRoute, proxy); err != nil {
		return err
	}
	return verifyPublicationLogs(h, value, logs, carriers)
}

// The caller authenticates the proxy and both block roots. Each wrapper log
// then refers to the same transaction-local Blob list, regardless of g.
func verifyPublicationLogs(h *types.Header, value executionBlock, logs []types.Log, carriers map[l1Event]publicationCarrier) error {
	transactions := value.block.Transactions()
	firstBlob := make([]int, len(transactions))
	var blobIndex int
	for i, tx := range transactions {
		firstBlob[i] = blobIndex
		blobIndex += len(tx.BlobHashes())
	}
	for _, log := range logs {
		if h.Hash() != log.BlockHash {
			return errors.New("publication log belongs to a different L1 block")
		}
		_, tx, err := authenticateLog(value, log)
		if err != nil {
			return err
		}
		if log.Topics[0] == daPublished {
			transaction := transactions[tx]
			if transaction.Type() != types.BlobTxType {
				return errors.New("DA publication is not a Blob transaction")
			}
			carriers[eventPoint(log)] = publicationCarrier{transaction.BlobHashes(), BeaconBlobLocation{h.Time, firstBlob[tx]}}
		}
	}
	return nil
}
