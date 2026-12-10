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
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

type BatchPublication struct {
	Manifest            da.BatchManifest
	BlobVersionedHashes []common.Hash
	Accepted            checkpoint.VerifiedAccepted
	ID                  common.Hash
	BeaconBlobs         [][]BeaconBlobLocation `json:"-"`
	finalized           bool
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
func (b BatchPublication) Finalized() bool { return b.finalized }

type publicationAnchor struct {
	ConsensusHeight                        uint64
	ConsensusBlockID, ConsensusStateRoot   common.Hash
	ExecutionHeight                        uint64
	ExecutionBlockHash, ExecutionStateRoot common.Hash
	Outbox                                 protocol.OutboxCheckpoint
}

func (a publicationAnchor) record(batch common.Hash) checkpoint.VerifiedAccepted {
	head := protocol.Head{H: a.ConsensusHeight, E: a.ExecutionHeight, BlockID: a.ConsensusBlockID, ConsensusRoot: a.ConsensusStateRoot, ExecutionHash: a.ExecutionBlockHash, ExecutionRoot: a.ExecutionStateRoot}
	return checkpoint.VerifiedAccepted{Head: head, BatchID: batch, Outbox: a.Outbox}
}

type publicationIndex struct {
	Finality                 l1source.Evidence
	RegisteredID, AcceptedID common.Hash
	Registration             checkpoint.Registration
	Registry                 checkpoint.AccountOpening
	Target                   checkpoint.AcceptedEvidence
	Ranges                   []publicationRange
}

type publicationRange struct {
	Accept, Register types.Log
	Blobs            []types.Log
}

type publicationBlock struct {
	Transactions          []*types.Transaction
	Receipts              []*types.Receipt
	Proxy, Implementation checkpoint.AccountOpening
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
	args := abiArgs("uint64", "uint64", "bytes32", "bytes32")
	args[0].Name, args[1].Name = "start", "end"
	args[2].Name, args[2].Indexed = "accepted", true
	args[3].Name, args[3].Indexed = "batch", true
	args = append(args, abi.Argument{Name: "parent", Type: anchor}, abi.Argument{Name: "post", Type: anchor})
	return abi.NewEvent("RangeAccepted", "RangeAccepted", false, args)
}()

func acceptedRange(event abi.Event, log types.Log) (start, end uint64, parent, post publicationAnchor, err error) {
	if len(log.Topics) != 3 || log.Topics[0] != event.ID {
		err = errors.New("invalid RangeAccepted topics")
		return
	}
	args, err := event.Inputs.NonIndexed().Unpack(log.Data)
	if err != nil {
		return
	}
	start, end = args[0].(uint64), args[1].(uint64)
	parent = *abi.ConvertType(args[2], new(publicationAnchor)).(*publicationAnchor)
	post = *abi.ConvertType(args[3], new(publicationAnchor)).(*publicationAnchor)
	if start == 0 || start-1 != parent.ConsensusHeight || post.ConsensusHeight != end || start > end {
		err = errors.New("invalid RangeAccepted endpoints")
	}
	return
}

func (index publicationIndex) verify(image *genesis.Image, r route) (l1source.Anchor, checkpoint.VerifiedAccepted, error) {
	auth := image.SourceAuthority()
	final, err := l1source.Authenticate(auth, index.Finality)
	if err != nil {
		return final, checkpoint.VerifiedAccepted{}, err
	}
	ok, err := verifyRegistryOpening(final.State, r, checkpoint.RegistrationSlot(index.RegisteredID), index.Registry)
	if err != nil || !ok {
		return final, checkpoint.VerifiedAccepted{}, errors.Join(err, errors.New("missing authenticated HistoryRegistry registration"))
	}
	if index.Registration.Network != auth.Genesis {
		return final, checkpoint.VerifiedAccepted{}, errors.New("wrong L1 registration network")
	}
	anchor, err := index.Registration.Anchor(index.RegisteredID, auth.GloasEpoch, auth.Preset)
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
	err = request(ctx, func(ctx context.Context) error {
		return el.Client().CallContext(ctx, &index.Registry, "eth_getProof", r.Registry,
			[]common.Hash{checkpoint.RegistrationSlot(registered)}, rpc.BlockNumberOrHashWithHash(final.Execution, true))
	})
	if err != nil {
		return err
	}
	_, target, err := index.verify(image, r)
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
	el, err := openExecution(ctx, independent)
	if err != nil {
		return nil, nil, final, err
	}

	second, err := openExecution(ctx, ref)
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

func readPublicationLogs(ctx context.Context, el *ethclient.Client, event abi.Event, r route, through uint64) (publicationLogs, error) {
	index := publicationLogs{make(map[uint64]types.Log), make(map[common.Hash]types.Log), make(map[common.Hash][]types.Log)}
	for first := r.FromBlock; first <= through; {
		last := first + min(l1LogWindow-1, through-first)
		query := ethereum.FilterQuery{FromBlock: new(big.Int).SetUint64(first), ToBlock: new(big.Int).SetUint64(last), Addresses: []common.Address{r.Address}, Topics: [][]common.Hash{{event.ID, batchRegistered, daPublished}}}
		var logs []types.Log
		err := request(ctx, func(ctx context.Context) error {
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
			_, end, _, _, err := acceptedRange(event, log)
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
	var ranges []publicationRange
	for end := target; end != 0; {
		a, ok := logs.byEnd[end]
		if !ok {
			return nil, fmt.Errorf("missing RangeAccepted at H%d", end)
		}
		start, _, _, _, err := acceptedRange(event, a)
		if err != nil {
			return nil, err
		}
		id := a.Topics[2]
		reg, ok := logs.registration[id]
		if !ok {
			return nil, fmt.Errorf("missing registration for Batch %s", id)
		}
		b, err := parseRegistered(reg, r)
		if err != nil {
			return nil, err
		}
		selected, err := b.selectPublications(reg, a, logs.publications[id])
		if err != nil {
			return nil, err
		}
		entry := publicationRange{Accept: a, Register: reg, Blobs: selected}
		ranges = append(ranges, entry)
		end = start - 1
	}
	slices.Reverse(ranges)
	return ranges, nil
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
		for _, log := range append([]types.Log{batch.Accept, batch.Register}, batch.Blobs...) {
			blocks[log.BlockNumber] = append(blocks[log.BlockNumber], log)
		}
	}
	expected := final.Execution
	for number := final.Number; number >= r.FromBlock; number-- {
		header, err := atNumber(ctx, el, number)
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
	proxy, impl, err := r.proofs(ctx, reader.el, header.Hash(), checkpoint.AcceptedProofSlots(0))
	if err != nil {
		return err
	}
	block := publicationBlock{opened.block.Transactions(), opened.receipts, proxy, impl}
	if err := evidenceWrite(work, fmt.Sprintf("%d.block.json", header.Number.Uint64()), block); err != nil {
		return err
	}
	delete(reader.blocks, header.Hash())
	return nil
}

func VerifyPublications(ctx context.Context, image *genesis.Image, routeFile, dir string, through uint64, id common.Hash) ([]BatchPublication, error) {
	return verifyPublishedHistory(ctx, image, routeFile, dir, through, id, true)
}

// VerifyPublicationPrefix authenticates a retained publication index that may
// extend past the requested finalized endpoint.
func VerifyPublicationPrefix(ctx context.Context, image *genesis.Image, routeFile, dir string, through uint64, id common.Hash) ([]BatchPublication, error) {
	return verifyPublishedHistory(ctx, image, routeFile, dir, through, id, false)
}

func verifyPublishedHistory(ctx context.Context, image *genesis.Image, routeFile, dir string, through uint64, id common.Hash, exactEnd bool) ([]BatchPublication, error) {
	r, err := readRoute(routeFile, image)
	if err != nil {
		return nil, err
	}
	index, err := jsonfile.Read[publicationIndex](filepath.Join(dir, "publications.json"))
	if err != nil {
		return nil, err
	}
	final, target, err := index.verify(image, r)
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
	batches, err := verifyPublicationRanges(image, rangeAcceptedEvent, r, index.Ranges, carriers, target, index.AcceptedID)
	if err != nil {
		return nil, err
	}
	for i := range batches {
		batches[i].finalized = true
		if batches[i].Accepted.H == through && batches[i].ID == id {
			return batches[:i+1], nil
		}
	}
	return nil, errors.New("requested AcceptedID absent from finalized publication history")
}

func verifyPublicationRanges(image *genesis.Image, event abi.Event, r route, ranges []publicationRange, carriers map[l1Event]publicationCarrier, target checkpoint.VerifiedAccepted, id common.Hash) ([]BatchPublication, error) {
	gen := chainview.NewRecords(protocol.Head{}, image, nil, nil, common.Hash{}, nil).GenesisHead()
	gen.Time = 0
	parent := checkpoint.VerifiedAccepted{Head: gen}
	var result []BatchPublication
	var prior types.Log
	for _, entry := range ranges {
		if prior.BlockNumber != 0 && !earlierLog(prior, entry.Accept) {
			return nil, errors.New("accepted events are out of L1 order")
		}
		prior = entry.Accept
		start, end, before, after, err := acceptedRange(event, entry.Accept)
		if err != nil {
			return nil, err
		}
		b, err := parseRegistered(entry.Register, r)
		if err != nil {
			return nil, err
		}
		m := b.manifest
		if !earlierLog(entry.Register, entry.Accept) || b.id != entry.Accept.Topics[2] ||
			m.StartHeight != start || m.EndHeight != end || before.record(parent.BatchID) != parent ||
			m.ParentBlockID != before.ConsensusBlockID || m.LastBlockID != after.ConsensusBlockID {
			return nil, fmt.Errorf("discontinuous Accepted history for Batch %s", b.id)
		}
		hashes, locations, err := b.verifyPublicationCoverage(entry, carriers)
		if err != nil {
			return nil, err
		}
		parent = after.record(b.id)
		if err := parent.CheckID(r.AcceptedRoute, entry.Accept.Topics[1]); err != nil {
			return nil, fmt.Errorf("accepted H%d: %w", parent.H, err)
		}
		result = append(result, BatchPublication{Manifest: m, BlobVersionedHashes: hashes, BeaconBlobs: locations, Accepted: parent, ID: entry.Accept.Topics[1]})
	}
	if len(result) == 0 || parent != target || result[len(result)-1].ID != id {
		return nil, errors.New("archived publication ranges differ from proved Accepted target")
	}
	return result, nil
}

func (b *batch) verifyPublicationCoverage(entry publicationRange, carriers map[l1Event]publicationCarrier) ([]common.Hash, [][]BeaconBlobLocation, error) {
	hashes := make([]common.Hash, b.manifest.BlobCount())
	locations := make([][]BeaconBlobLocation, len(hashes))
	for _, log := range entry.Blobs {
		offset, count, err := b.publicationSlice(log)
		carrier := carriers[eventPoint(log)]
		part := carrier.Hashes
		if err != nil || !earlierLog(entry.Register, log) || !earlierLog(log, entry.Accept) || len(part) != count {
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
			return verifyPublicationBlock(r, h, opened, data.Proxy, data.Implementation, logs, carriers)
		},
	)
}

func verifyPublicationChain(ctx context.Context, r route, tip l1Point, ranges []publicationRange,
	headerAt func(context.Context, uint64) (*types.Header, error),
	checkBlock func(context.Context, *types.Header, []types.Log, map[l1Event]publicationCarrier) error,
) (map[l1Event]publicationCarrier, error) {
	events := make(map[uint64][]types.Log)
	for _, entry := range ranges {
		for _, log := range append([]types.Log{entry.Accept, entry.Register}, entry.Blobs...) {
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

func verifyPublicationBlock(r route, h *types.Header, value executionBlock, proxy, implementation checkpoint.AccountOpening, logs []types.Log, carriers map[l1Event]publicationCarrier) error {
	if _, err := checkpoint.VerifyLatestAcceptedAt(h.Root, r.AcceptedRoute, proxy, implementation); err != nil {
		return err
	}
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
