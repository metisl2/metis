package publication

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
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

func TestPublicationEvidenceUsesPositionsBeforeAcceptance(t *testing.T) {
	hashes := []common.Hash{{1, 4}, {1, 4}, {1, 5}, {1, 6}, {1, 7}, {1, 8}, {1, 9}, {1, 10}, {1, 11}}
	b := registeredManifest{id: common.Hash{1}, Manifest: da.BatchManifest{EncodedLength: 8*da.BlobCapacity + 1, BlobHashesRoot: da.BlobHashRoot(hashes)}}
	entry := Member{Register: types.Log{BlockNumber: 2, TxIndex: 1, Index: 3}}
	accept := types.Log{BlockNumber: 2, TxIndex: 4, Index: 7}
	carriers := make(map[Event]Carrier)
	build := func(group uint32, index, tx uint, part []common.Hash) types.Log {
		t.Helper()
		data := word(uint64(group)).Bytes()
		log := types.Log{BlockNumber: 2, TxIndex: tx, Index: index, TxHash: common.Hash{byte(tx)}, Data: data, Topics: []common.Hash{DAPublished, b.id}}
		carriers[EventPoint(log)] = Carrier{part, BeaconBlobLocation{8, int(index)}}
		return log
	}
	first := build(1, 4, 1, hashes[6:])
	second := build(0, 5, 2, hashes[:6])
	duplicate := build(0, 6, 3, hashes[:6])
	tooEarly := build(0, 2, 1, hashes)
	tooLate := build(0, 8, 4, hashes)
	var err error
	entry.Blobs, err = b.selectPublications(entry.Register, accept, []types.Log{tooEarly, second, first, duplicate, tooLate})
	if err != nil {
		t.Fatal(err)
	}
	got, locations, err := b.VerifyCoverage(entry, accept, carriers)
	if err != nil || !slices.Equal(got, hashes) {
		t.Fatalf("overlapping publication coverage: %v, %v", got, err)
	}
	for i, refs := range locations {
		want := 2
		if i >= 6 {
			want = 1
		}
		if len(refs) != want {
			t.Fatalf("position %d sources: %v", i, refs)
		}
	}
	if _, err := b.selectPublications(entry.Register, accept, []types.Log{first, tooLate}); err == nil {
		t.Fatal("post-acceptance coverage was accepted")
	}
	for _, part := range [][]common.Hash{nil, {hashes[7], hashes[6], hashes[8]}, {hashes[6], hashes[7], {1, 9}}} {
		carriers[EventPoint(first)] = Carrier{Hashes: part}
		if _, _, err := b.VerifyCoverage(entry, accept, carriers); err == nil {
			t.Fatalf("substituted carrier was accepted: %v", part)
		}
	}
}

func TestPublicationGroupLogs(t *testing.T) {
	if DAPublished != common.HexToHash("0x44c207bde63c45d62caa42243d893ad84f973408cf3ebad54bca32556f184cda") ||
		BatchRegistered != common.HexToHash("0x38730cf6c4e8602cd3f6b76b5f4264af8471233dc5fe864821bc615b962d72d8") {
		t.Fatal("unexpected publication topics")
	}
	type vector struct {
		Name, ABI string
		BatchID   common.Hash
	}
	v, err := jsonfile.Read[struct{ Cases []vector }]("../../spec/testvectors/da/manifest-abi.json")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(v.Cases, func(c vector) bool { return c.Name == "minimum" })
	if i < 0 {
		t.Fatal("missing minimum Manifest")
	}
	raw, id := common.FromHex(v.Cases[i].ABI), v.Cases[i].BatchID
	var r Route
	r.Network = common.BytesToHash(raw[:32])
	reg := types.Log{Data: raw, Topics: []common.Hash{BatchRegistered, id}}
	if b, err := ParseRegistered(reg, r); err != nil || b.id != id {
		t.Fatal("registration", err)
	}
	padded := bytes.Clone(raw)
	padded[32] = 1
	wrapped := bytes.Join([][]byte{word(32).Bytes(), word(256).Bytes(), raw}, nil)
	for _, data := range [][]byte{raw[:255], append(bytes.Clone(raw), 0), wrapped, padded} {
		if _, err := ParseRegistered(types.Log{Data: data, Topics: reg.Topics}, r); err == nil {
			t.Fatal("accepted malformed registration", len(data))
		}
	}
	for _, topics := range [][]common.Hash{{BatchRegistered}, {BatchRegistered, id, id}, {BatchRegistered, word(1)}, {crypto.Keccak256Hash([]byte("BatchRegistered(bytes32,bytes)")), id}} {
		if _, err := ParseRegistered(types.Log{Data: raw, Topics: topics}, r); err == nil {
			t.Fatal("accepted registration topics", topics)
		}
	}
	l := types.Log{Topics: []common.Hash{DAPublished, id}, Data: word(1).Bytes()}
	for _, tc := range []struct{ n, start, count int }{{0, 0, 0}, {6, -1, 0}, {9, 6, 3}, {12, 6, 6}} {
		start, count, e := Extent(l, id, tc.n)
		if (e != nil) != (tc.start < 0) || (e == nil && (start != tc.start || count != tc.count)) {
			t.Fatal(tc, start, count, e)
		}
	}
	high := word(1)
	high[27] = 1
	for _, data := range [][]byte{nil, make([]byte, 4), make([]byte, 31), make([]byte, 33), make([]byte, 64), high.Bytes(), word(43).Bytes(), word(0xffffffff).Bytes()} {
		if _, _, e := Extent(types.Log{Data: data, Topics: l.Topics}, id, 256); e == nil {
			t.Fatal("accepted malformed group", data)
		}
	}
	for _, topics := range [][]common.Hash{{DAPublished}, {DAPublished, id, id}, {DAPublished, word(1)}, {crypto.Keccak256Hash([]byte("DAPublished(bytes32,uint32,uint32)")), id}} {
		if _, _, e := Extent(types.Log{Data: l.Data, Topics: topics}, id, 9); e == nil {
			t.Fatal("accepted publication topics", topics)
		}
	}
}

func TestWrapperGroupLocations(t *testing.T) {
	part := []common.Hash{{1, 1}, {1, 2}, {1, 3}, {1, 4}, {1, 5}, {1, 6}}
	all := slices.Concat(part, part)
	b := registeredManifest{id: word(7), Manifest: da.BatchManifest{EncodedLength: 12 * da.BlobCapacity, BlobHashesRoot: da.BlobHashRoot(all)}}
	member := Member{Register: types.Log{Index: 1, TxIndex: 1}}
	accept := types.Log{Index: 5, TxIndex: 2}
	carriers := make(map[Event]Carrier)
	header := &types.Header{Time: 8}
	prior := types.NewTx(&types.BlobTx{BlobHashes: part[:2]})
	wrapper := types.NewTx(&types.BlobTx{BlobHashes: part})
	paid := &types.Receipt{Status: 1, Logs: []*types.Log{&member.Register}}
	block := executionBlock{
		block:    types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: types.Transactions{prior, wrapper}}),
		receipts: []*types.Receipt{{Status: 1, Logs: []*types.Log{{}}}, paid},
	}
	for i, g := range []uint64{0, 1, 0} {
		l := types.Log{TxIndex: 1, TxHash: wrapper.Hash(), BlockHash: header.Hash(), Index: uint(i + 2), Topics: []common.Hash{DAPublished, b.id}, Data: word(g).Bytes()}
		member.Blobs = append(member.Blobs, l)
		paid.Logs = append(paid.Logs, &l)
	}
	slices.Reverse(member.Blobs)
	if err := verifyPublicationLogs(header, block, member.Blobs, carriers); err != nil {
		t.Fatal(err)
	}
	got, refs, err := b.VerifyCoverage(member, accept, carriers)
	if err != nil || !slices.Equal(got, all) {
		t.Fatal(got, err)
	}
	for i, loc := range refs {
		if len(loc) != 1 || loc[0] != (BeaconBlobLocation{8, 2 + i%6}) {
			t.Fatal(i, loc)
		}
	}
	member.Blobs = slices.Delete(member.Blobs, 1, 2)
	if _, _, err = b.VerifyCoverage(member, accept, carriers); err == nil {
		t.Fatal("duplicate g=0 replaced g=1")
	}
}

// Keep the event signature and bytes independent of the Go ABI descriptor.
// Logs are authenticated against receipts before this range check.
func TestPublicationProofConfigurations(t *testing.T) {
	// cast sig-event on the Solidity RangeAccepted declaration.
	topic := common.HexToHash("0xfd17024b9f693a81dee8ff93b798397c9272b922309423114596f7a68b48fe05")
	img := &genesis.Image{Execution: &core.Genesis{}, Commitments: genesis.Commitments{
		GenesisBlockID: word(10), ConsensusStateRoot: word(20), ExecutionBlockHash: word(30), ExecutionStateRoot: word(40),
	}}
	img.Schedule, _ = protocol.NewSchedule(1, 0, nil)
	var r Route
	r.Network, r.Instance = word(1), word(2)
	carriers := make(map[Event]Carrier)
	var ranges []publicationRange
	var target checkpoint.VerifiedAccepted
	var lastID common.Hash
	anchor := func(h uint64) []byte {
		var raw []byte
		for _, v := range []uint64{h, 10 + h, 20 + h, h, 30 + h, 40 + h, 0, 0, 0, 0} {
			w := word(v)
			raw = append(raw, w[:]...)
		}
		return raw
	}
	for h := uint64(1); h <= 2; h++ {
		hashes := []common.Hash{{1, byte(h)}}
		m := da.BatchManifest{NetworkInstanceID: r.Network, DACodecVersion: da.DevelopmentCodecVersion, EncodedLength: 1,
			StartHeight: h, EndHeight: h, ParentBlockID: word(9 + h), LastBlockID: word(10 + h),
			StartExecutionTime: 998 + h, EndExecutionTime: 998 + h,
			AuthListCommitment: word(50 + h), ReplayCommitment: word(60 + h), BlobHashesRoot: da.BlobHashRoot(hashes)}
		id, err := m.ID()
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := m.ABIEncode()
		if err != nil {
			t.Fatal(err)
		}
		reg := manifest
		data := word(0).Bytes()
		blob := types.Log{BlockNumber: h, Index: 1, Topics: []common.Hash{DAPublished, id}, Data: data}
		carriers[EventPoint(blob)] = Carrier{Hashes: hashes}
		height, config := word(h), word(70+h)
		commitment, _ := da.BatchCommitment([]common.Hash{id})
		offset, count := word(24*32), word(1)
		lastID = crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), r.Network[:], r.Instance[:], commitment[:], config[:], anchor(h))
		ranges = append(ranges, publicationRange{
			Batches: []Member{{Register: types.Log{BlockNumber: h, Topics: []common.Hash{BatchRegistered, id}, Data: reg},
				Blobs: []types.Log{blob}}},
			Accept: types.Log{BlockNumber: h, Index: 2, Topics: []common.Hash{topic, lastID, commitment},
				Data: bytes.Join([][]byte{height[:], height[:], anchor(h - 1), anchor(h), config[:], offset[:], count[:], id[:]}, nil)},
		})
		target = checkpoint.VerifiedAccepted{BatchCommitment: commitment, ProofConfigHash: config,
			H: h, E: h, BlockID: word(10 + h), ConsensusRoot: word(20 + h), ExecutionHash: word(30 + h), ExecutionRoot: word(40 + h)}
	}
	got, err := verifyPublicationRanges(img, rangeAcceptedEvent, r, ranges, carriers, target, lastID)
	if err != nil || len(got) != 2 || got[0].Accepted.ProofConfigHash != word(71) || got[1].Accepted.ProofConfigHash != word(72) {
		t.Fatal("failed to reconstruct the two proof configurations", err)
	}
	copy(ranges[0].Accept.Data[22*32:], target.ProofConfigHash[:])
	if _, err := verifyPublicationRanges(img, rangeAcceptedEvent, r, ranges, carriers, target, lastID); err == nil {
		t.Fatal("substituted the later configuration for the first Accepted event")
	}
}

func TestBatchCommitmentMatchesSettlementContract(t *testing.T) {
	a, b, c := crypto.Keccak256Hash([]byte("a")), crypto.Keccak256Hash([]byte("b")), crypto.Keccak256Hash([]byte("c"))
	// batchCommitment of keccak256("a"), keccak256("b") and keccak256("c") in
	// SettlementRange.sol, also pinned in L1Settlement.t.sol.
	one := common.HexToHash("0x5469d76be6d9a0e13088bf492ce06ccb1e5a996df35b4309ceaee9e16f0f23a2")
	pair := common.HexToHash("0x6cc7b7ece8b5d04cf287c35347a02dffb475abdcd1aea7e4a32ec2e38eef6dc8")
	three := common.HexToHash("0x4aac8551ee2bd83f6ca4265387cbfb3f604f15d817ecd26c62bb081492d08460")
	if _, ok := da.BatchCommitment(nil); ok {
		t.Fatal("committed to no Batch")
	}
	if got, ok := da.BatchCommitment([]common.Hash{a}); !ok || got != one || got == a {
		t.Fatalf("one Batch: %s", got)
	}
	if got, _ := da.BatchCommitment([]common.Hash{a, b}); got != pair {
		t.Fatalf("two Batches: %s", got)
	}
	if got, _ := da.BatchCommitment([]common.Hash{a, b, c}); got != three {
		t.Fatalf("three Batches: %s", got)
	}
	// No commitment stands in a list for the Batches it commits to.
	if got, _ := da.BatchCommitment([]common.Hash{pair, c}); got == three {
		t.Fatal("the commitment to two Batches stands for them")
	}
	if got, _ := da.BatchCommitment([]common.Hash{three}); got == three {
		t.Fatal("a commitment commits to itself")
	}
	if got, _ := da.BatchCommitment([]common.Hash{b, a}); got == pair {
		t.Fatal("commitment ignores the Batch order")
	}
}

// settlementFixture builds settlement logs the way L1Settlement emits them.
// Every log is placed in its own L1 block, in the order it is created.
type settlementFixture struct {
	t        *testing.T
	image    *genesis.Image
	event    abi.Event
	r        Route
	genesis  publicationAnchor
	carriers map[Event]Carrier
	block    uint64
}

type registeredTestBatch struct {
	id                common.Hash
	hash              common.Hash
	register, publish types.Log
}

func (b registeredTestBatch) logs() []types.Log { return []types.Log{b.register, b.publish} }

func (b registeredTestBatch) member() Member {
	return Member{Register: b.register, Blobs: []types.Log{b.publish}}
}

func newSettlementFixture(t *testing.T) *settlementFixture {
	t.Helper()
	image, err := genesis.BuildApproved("../../spec/genesis", "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := jsonfile.Read[struct{ ABI json.RawMessage }]("../../contracts/out/L1Settlement.sol/L1Settlement.json")
	if err != nil {
		t.Fatal(err)
	}
	contract, err := abi.JSON(bytes.NewReader(artifact.ABI))
	if err != nil {
		t.Fatal(err)
	}
	f := &settlementFixture{t: t, image: image, event: contract.Events["RangeAccepted"], carriers: make(map[Event]Carrier)}
	f.r.Network, f.r.Instance = image.NetworkInstanceID(), common.Hash{2}
	f.r.Address, f.r.FromBlock = common.Address{4}, 1
	head := chainview.NewRecords(protocol.Head{}, image, nil, nil, common.Hash{}, nil).GenesisHead()
	f.genesis = publicationAnchor{ConsensusBlockID: head.BlockID, ConsensusStateRoot: head.ConsensusRoot,
		ExecutionHeight: head.E, ExecutionBlockHash: head.ExecutionHash, ExecutionStateRoot: head.ExecutionRoot}
	return f
}

// anchor is the state at consensus height h. Height zero is the Genesis head.
func (f *settlementFixture) anchor(h uint64) publicationAnchor {
	if h == 0 {
		return f.genesis
	}
	return publicationAnchor{ConsensusHeight: h, ConsensusBlockID: common.Hash{0xb, byte(h)}, ConsensusStateRoot: common.Hash{0xc, byte(h)},
		ExecutionHeight: f.genesis.ExecutionHeight + h, ExecutionBlockHash: common.Hash{0xd, byte(h)}, ExecutionStateRoot: common.Hash{0xe, byte(h)}}
}

func (f *settlementFixture) log(data []byte, topics ...common.Hash) types.Log {
	f.block++
	return types.Log{Address: f.r.Address, Topics: topics, Data: data, BlockNumber: f.block,
		BlockHash: common.Hash{0xa, byte(f.block >> 8), byte(f.block)}, TxHash: common.Hash{0xf, byte(f.block >> 8), byte(f.block)}}
}

// batch registers a one-Blob Manifest for the heights start through end on the
// fixture's blocks and publishes its Blob. Manifests that differ only in
// variant compete for the same heights and blocks.
func (f *settlementFixture) batch(start, end uint64, variant byte) registeredTestBatch {
	f.t.Helper()
	b := registeredTestBatch{hash: common.Hash{1, byte(start), variant}}
	m := da.BatchManifest{NetworkInstanceID: f.r.Network, DACodecVersion: da.DevelopmentCodecVersion, AuthListCommitment: common.Hash{9},
		StartHeight: start, EndHeight: end, ParentBlockID: f.anchor(start - 1).ConsensusBlockID, LastBlockID: f.anchor(end).ConsensusBlockID,
		StartExecutionTime: 1000 + start, EndExecutionTime: 1000 + end,
		ReplayCommitment: common.Hash{8, variant}, EncodedLength: 1, BlobHashesRoot: da.BlobHashRoot([]common.Hash{b.hash})}
	var err error
	if b.id, err = m.ID(); err != nil {
		f.t.Fatal(err)
	}
	encoded, err := m.ABIEncode()
	if err != nil {
		f.t.Fatal(err)
	}
	b.register = f.log(encoded, BatchRegistered, b.id)
	b.publish = f.log(word(0).Bytes(), DAPublished, b.id)
	f.carriers[EventPoint(b.publish)] = Carrier{[]common.Hash{b.hash}, BeaconBlobLocation{Timestamp: b.publish.BlockNumber}}
	return b
}

// accept emits RangeAccepted from parent to post for a Batch commitment, with
// the AcceptedID the contract derives from the stored record.
func (f *settlementFixture) accept(parent, post publicationAnchor, commitment common.Hash) types.Log {
	f.t.Helper()
	data, err := f.event.Inputs.NonIndexed().Pack(parent.ConsensusHeight+1, post.ConsensusHeight, parent, post, common.Hash{3}, [][32]byte{})
	if err != nil {
		f.t.Fatal(err)
	}
	record := post.testRecord(commitment).RecordABI()
	id := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ACCEPTED_V1")), f.r.Network[:], f.r.Instance[:], record)
	return f.log(data, f.event.ID, id, commitment)
}

// named returns the acceptance with these Batch IDs as the ones its event
// names. accept leaves the list empty, so that a test chooses the names apart
// from the commitment.
func (f *settlementFixture) named(accept types.Log, ids ...common.Hash) types.Log {
	f.t.Helper()
	args, err := f.event.Inputs.NonIndexed().Unpack(accept.Data)
	if err != nil {
		f.t.Fatal(err)
	}
	list := make([][32]byte, len(ids))
	for i, id := range ids {
		list[i] = id
	}
	args[5] = list
	if accept.Data, err = f.event.Inputs.NonIndexed().Pack(args...); err != nil {
		f.t.Fatal(err)
	}
	return accept
}

// resolve reads the logs as one eth_getLogs response and resolves the Accepted
// history through the acceptance target.
func (f *settlementFixture) resolve(target types.Log, logs ...[]types.Log) ([]publicationRange, error) {
	f.t.Helper()
	index := newPublicationLogs()
	if err := index.add(slices.Concat(logs...), f.event, f.r.Address, 1, f.block); err != nil {
		f.t.Fatal(err)
	}
	_, end, _, _, _, err := acceptedRange(f.event, target)
	if err != nil {
		f.t.Fatal(err)
	}
	return index.ranges(f.event, f.r, end)
}

// verify checks ranges against the Accepted record of the acceptance target.
func (f *settlementFixture) verify(target types.Log, ranges []publicationRange) ([]Settlement, error) {
	f.t.Helper()
	_, _, _, post, _, err := acceptedRange(f.event, target)
	if err != nil {
		f.t.Fatal(err)
	}
	return verifyPublicationRanges(f.image, f.event, f.r, ranges, f.carriers, post.testRecord(target.Topics[2]), target.Topics[1])
}

func batchIDs(settlement Settlement) []common.Hash {
	ids := make([]common.Hash, len(settlement.Batches))
	for i, b := range settlement.Batches {
		ids[i] = b.BatchID
	}
	return ids
}

func TestSettlementOfSeveralBatches(t *testing.T) {
	f := newSettlementFixture(t)
	// One Batch, then three Batches in one settlement, then one Batch again.
	a := f.batch(1, 2, 0)
	// one returns the commitment to a single Batch, which is not its ID.
	one := func(id common.Hash) common.Hash {
		commitment, _ := da.BatchCommitment([]common.Hash{id})
		return commitment
	}
	first := f.accept(f.anchor(0), f.anchor(2), one(a.id))
	b := f.batch(3, 4, 0)
	// A second registration for the same height and blocks as c, earlier on L1.
	competing := f.batch(5, 5, 1)
	c, d := f.batch(5, 5, 0), f.batch(6, 8, 0)
	commitment, _ := da.BatchCommitment([]common.Hash{b.id, c.id, d.id})
	second := f.accept(f.anchor(2), f.anchor(8), commitment)
	e := f.batch(9, 9, 0)
	third := f.accept(f.anchor(8), f.anchor(9), one(e.id))
	prefix := slices.Concat(a.logs(), []types.Log{f.named(first, a.id)})
	suffix := slices.Concat(e.logs(), []types.Log{f.named(third, e.id)})
	accepted := []types.Log{f.named(second, b.id, c.id, d.id)}
	wantRejected := func(t *testing.T, err error, reason string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected %q, got %v", reason, err)
		}
	}
	// replaced returns the verified evidence of the three-Batch settlement
	// with its members and acceptance replaced.
	replaced := func(accept types.Log, members ...registeredTestBatch) []publicationRange {
		entry := publicationRange{Accept: f.named(accept, b.id, c.id, d.id)}
		for _, member := range members {
			entry.Batches = append(entry.Batches, member.member())
		}
		return []publicationRange{{Accept: f.named(first, a.id), Batches: []Member{a.member()}}, entry}
	}

	for _, alternative := range [][]types.Log{nil, competing.logs()} {
		ranges, err := f.resolve(third, prefix, b.logs(), alternative, c.logs(), d.logs(), accepted, suffix)
		if err != nil {
			t.Fatal(err)
		}
		settlements, err := f.verify(third, ranges)
		if err != nil || len(settlements) != 3 {
			t.Fatalf("history with a three-Batch settlement: %d, %v", len(settlements), err)
		}
		single, several, last := settlements[0], settlements[1], settlements[2]
		if !slices.Equal(batchIDs(single), []common.Hash{a.id}) || single.Accepted.BatchCommitment != one(a.id) || single.AcceptedID != first.Topics[1] {
			t.Fatalf("single-Batch settlement changed: %+v", single)
		}
		if !slices.Equal(batchIDs(several), []common.Hash{b.id, c.id, d.id}) {
			t.Fatalf("settled Batches resolved as %v", batchIDs(several))
		}
		if several.Accepted.BatchCommitment != commitment || several.AcceptedID != second.Topics[1] || several.Accepted.H != 8 || several.Accepted.BlockID != f.anchor(8).ConsensusBlockID {
			t.Fatalf("settlement endpoint differs from the event: %+v", several.Accepted)
		}
		for i, member := range []registeredTestBatch{b, c, d} {
			got := several.Batches[i]
			if !slices.Equal(got.BlobVersionedHashes, []common.Hash{member.hash}) || len(got.BeaconBlobs) != 1 ||
				!slices.Equal(got.BeaconBlobs[0], []BeaconBlobLocation{{Timestamp: member.publish.BlockNumber}}) {
				t.Fatalf("Batch %d lost its own publication: %+v", i, got)
			}
		}
		// The following settlement continues from the commitment, not from a Batch ID.
		if !slices.Equal(batchIDs(last), []common.Hash{e.id}) || last.Accepted.BatchCommitment != one(e.id) || last.AcceptedID != third.Topics[1] {
			t.Fatalf("settlement after several Batches: %+v", last)
		}
		for _, settlement := range settlements {
			if settlement.Finalized() {
				t.Fatal("range verification alone marked a settlement finalized")
			}
		}
	}

	// rejected resolves the history through an acceptance, which the reader
	// does from the events alone, and requires verification to refuse it.
	rejected := func(t *testing.T, target types.Log, reason string, logs ...[]types.Log) {
		t.Helper()
		ranges, err := f.resolve(target, logs...)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.verify(target, ranges)
		wantRejected(t, err, reason)
	}
	t.Run("missing registration", func(t *testing.T) {
		_, err := f.resolve(second, prefix, b.logs(), []types.Log{c.publish}, d.logs(), accepted)
		wantRejected(t, err, "missing registration for Batch "+c.id.String())
		_, err = f.verify(second, replaced(second, b, d))
		wantRejected(t, err, "registered Batch count differs")
		_, err = f.verify(second, replaced(second))
		wantRejected(t, err, "no registered Batch")
	})
	t.Run("reordered", func(t *testing.T) {
		for _, order := range [][]registeredTestBatch{{c, b, d}, {b, d, c}, {d, c, b}} {
			_, err := f.verify(second, replaced(second, order...))
			wantRejected(t, err, "discontinuous Accepted history")
		}
		// An acceptance of the same Batches in another order names no
		// contiguous registered history.
		swapped, _ := da.BatchCommitment([]common.Hash{c.id, b.id, d.id})
		other := f.accept(f.anchor(2), f.anchor(8), swapped)
		rejected(t, other, "discontinuous Accepted history", prefix, b.logs(), c.logs(), d.logs(), []types.Log{f.named(other, c.id, b.id, d.id)})
		_, err := f.verify(other, replaced(other, b, c, d))
		wantRejected(t, err, "registered Batches differ from the commitment")
	})
	t.Run("names differ from commitment", func(t *testing.T) {
		// The event's list is only a hint. One that names the Batches in the
		// settled order under another commitment, leaves one out, or names a
		// competing Manifest that links the same blocks, does not fold to the
		// commitment of the acceptance.
		swapped, _ := da.BatchCommitment([]common.Hash{c.id, b.id, d.id})
		other := f.accept(f.anchor(2), f.anchor(8), swapped)
		rejected(t, other, "registered Batches differ from the commitment", prefix, b.logs(), c.logs(), d.logs(), []types.Log{f.named(other, b.id, c.id, d.id)})
		rejected(t, second, "discontinuous Accepted history", prefix, b.logs(), c.logs(), d.logs(), []types.Log{f.named(second, b.id, d.id)})
		rejected(t, second, "registered Batches differ from the commitment", prefix, b.logs(), competing.logs(), c.logs(), d.logs(), []types.Log{f.named(second, b.id, competing.id, d.id)})
		_, err := f.verify(second, replaced(second, b, competing, d))
		wantRejected(t, err, "registered Batches differ from the commitment")
	})
	t.Run("unnamed Batches", func(t *testing.T) {
		// The commitment names no Batch, so the event must.
		_, err := f.resolve(second, prefix, b.logs(), c.logs(), d.logs(), []types.Log{second})
		wantRejected(t, err, "no Batch named by the range accepted at H")
	})
	t.Run("event extent", func(t *testing.T) {
		ids := make([]common.Hash, da.MaxSettlementBatches)
		for i := range ids {
			ids[i][31] = byte(i + 1)
		}
		if got, err := acceptedBatches(f.event, f.named(second, ids...)); err != nil || !slices.Equal(got, ids) {
			t.Fatal("full settlement event", err)
		}
		_, err := acceptedBatches(f.event, f.named(second, append(ids, common.Hash{99})...))
		wantRejected(t, err, "oversized RangeAccepted")
		trailing := f.named(second, ids[0])
		trailing.Data = append(trailing.Data, 0)
		_, err = acceptedBatches(f.event, trailing)
		wantRejected(t, err, "non-canonical RangeAccepted")
	})
	t.Run("incomplete coverage", func(t *testing.T) {
		for _, uncovered := range []registeredTestBatch{b, c, d} {
			logs := slices.DeleteFunc(slices.Concat(b.logs(), c.logs(), d.logs()), func(log types.Log) bool {
				return log.BlockNumber == uncovered.publish.BlockNumber
			})
			_, err := f.resolve(second, prefix, logs, accepted)
			wantRejected(t, err, "incomplete publication coverage for Batch "+uncovered.id.String())
			ranges := replaced(second, b, c, d)
			for i := range ranges[1].Batches {
				if ranges[1].Batches[i].Register.BlockNumber == uncovered.register.BlockNumber {
					ranges[1].Batches[i].Blobs = nil
				}
			}
			_, err = f.verify(second, ranges)
			wantRejected(t, err, "invalid KZG versioned hash")
		}
		// A publication after the acceptance does not cover the Batch.
		late := d
		late.publish.BlockNumber = second.BlockNumber + 1
		f.carriers[EventPoint(late.publish)] = f.carriers[EventPoint(d.publish)]
		_, err := f.resolve(second, prefix, b.logs(), c.logs(), late.logs(), accepted)
		wantRejected(t, err, "incomplete publication coverage")
		_, err = f.verify(second, replaced(second, b, c, late))
		wantRejected(t, err, "invalid publication for Batch")
		// A carrier with another Blob hash is not the Manifest's Blob.
		ranges := replaced(second, b, c, d)
		original := f.carriers[EventPoint(c.publish)]
		f.carriers[EventPoint(c.publish)] = Carrier{Hashes: []common.Hash{{1, 0xff}}}
		_, err = f.verify(second, ranges)
		f.carriers[EventPoint(c.publish)] = original
		wantRejected(t, err, "ordered blob hashes differ from manifest")
	})
	t.Run("registration after acceptance", func(t *testing.T) {
		late := c
		late.register.BlockNumber = second.BlockNumber + 1
		// Its publication does not precede the registration, so the reader
		// already finds the Batch uncovered.
		_, err := f.resolve(second, prefix, b.logs(), late.logs(), d.logs(), accepted)
		wantRejected(t, err, "incomplete publication coverage for Batch "+c.id.String())
		_, err = f.verify(second, replaced(second, b, late, d))
		wantRejected(t, err, "discontinuous Accepted history")
	})
	t.Run("last block differs from post anchor", func(t *testing.T) {
		post := f.anchor(8)
		post.ConsensusBlockID[31] ^= 1
		other := f.accept(f.anchor(2), post, commitment)
		rejected(t, other, "discontinuous Accepted history for Batch "+d.id.String(), prefix, b.logs(), c.logs(), d.logs(), []types.Log{f.named(other, b.id, c.id, d.id)})
		_, err := f.verify(other, replaced(other, b, c, d))
		wantRejected(t, err, "discontinuous Accepted history for Batch "+d.id.String())
	})
	t.Run("first block differs from parent anchor", func(t *testing.T) {
		parent := f.anchor(2)
		parent.ConsensusBlockID[31] ^= 1
		other := f.accept(parent, f.anchor(8), commitment)
		rejected(t, other, "discontinuous Accepted history", prefix, b.logs(), c.logs(), d.logs(), []types.Log{f.named(other, b.id, c.id, d.id)})
		_, err := f.verify(other, replaced(other, b, c, d))
		wantRejected(t, err, "discontinuous Accepted history")
	})
}

// Registrations that compete for the same heights do not make a settlement
// harder to resolve: the acceptance names its Batches.
func TestSettlementIsResolvedByName(t *testing.T) {
	f := newSettlementFixture(t)
	const heights = 17
	var logs []types.Log
	var ids []common.Hash
	for h := uint64(1); h <= heights; h++ {
		settled, competing := f.batch(h, h, 0), f.batch(h, h, 1)
		logs = append(logs, competing.logs()...)
		logs = append(logs, settled.logs()...)
		ids = append(ids, settled.id)
	}
	commitment, _ := da.BatchCommitment(ids)
	accept := f.accept(f.anchor(0), f.anchor(heights), commitment)
	ranges, err := f.resolve(accept, logs, []types.Log{f.named(accept, ids...)})
	if err != nil {
		t.Fatal(err)
	}
	settlements, err := f.verify(accept, ranges)
	if err != nil || len(settlements) != 1 || !slices.Equal(batchIDs(settlements[0]), ids) {
		t.Fatalf("settlement of %d named Batches: %v", heights, err)
	}
}

// The safe view walks the Accepted records back by the first height of each
// settlement. The record's commitment names no Batch, so the start comes from
// the Batches RangeAccepted names, which must have the commitment.
func TestSettlementStart(t *testing.T) {
	f := newSettlementFixture(t)
	commit := func(ids ...common.Hash) common.Hash {
		commitment, _ := da.BatchCommitment(ids)
		return commitment
	}
	a := f.batch(1, 2, 0)
	first := f.accept(f.anchor(0), f.anchor(2), commit(a.id))
	b, c, d := f.batch(3, 4, 0), f.batch(5, 5, 0), f.batch(6, 8, 0)
	second := f.accept(f.anchor(2), f.anchor(8), commit(b.id, c.id, d.id))
	registered := slices.Concat(a.logs(), b.logs(), c.logs(), d.logs())
	start := func(accept types.Log, commitment common.Hash, end uint64, logs ...types.Log) (uint64, error) {
		t.Helper()
		server := rpc.NewServer()
		if err := server.RegisterName("eth", logSource(slices.Concat(registered, logs))); err != nil {
			t.Fatal(err)
		}
		defer server.Stop()
		el := ethclient.NewClient(rpc.DialInProc(server))
		defer el.Close()
		got, _, err := f.r.SettlementStart(t.Context(), el, f.block+8, accept.Topics[1], commitment, end)
		return got, err
	}
	if got, err := start(first, commit(a.id), 2, f.named(first, a.id)); err != nil || got != 1 {
		t.Fatalf("settlement of one Batch: %d, %v", got, err)
	}
	if got, err := start(second, commit(b.id, c.id, d.id), 8, f.named(second, b.id, c.id, d.id)); err != nil || got != 3 {
		t.Fatalf("settlement of three Batches: %d, %v", got, err)
	}
	for name, logs := range map[string][]types.Log{
		"no acceptance":          {},
		"no Batches named":       {second},
		"other Batches":          {f.named(second, c.id, d.id)},
		"Batches in other order": {f.named(second, c.id, b.id, d.id)},
		"commitment as the ID":   {f.named(second, commit(b.id, c.id, d.id))},
	} {
		if _, err := start(second, commit(b.id, c.id, d.id), 8, logs...); !errors.Is(err, l1source.ErrReferencePending) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The record's end bounds the Batch: a single Batch ends there.
	if _, err := start(first, commit(a.id), 3, f.named(first, a.id)); !errors.Is(err, l1source.ErrReferencePending) {
		t.Fatalf("Batch ending elsewhere: %v", err)
	}
}

func (a publicationAnchor) testRecord(commitment common.Hash) checkpoint.VerifiedAccepted {
	return checkpoint.VerifiedAccepted{StateAnchor: a.anchor(), BatchCommitment: commitment, ProofConfigHash: common.Hash{3}}
}

func word(n uint64) (w common.Hash) {
	binary.BigEndian.PutUint64(w[24:], n)
	return w
}

type logSource []types.Log

func (logs logSource) GetLogs(filter struct{ FromBlock, ToBlock hexutil.Uint64 }) []types.Log {
	result := make([]types.Log, 0)
	for _, entry := range logs {
		if entry.BlockNumber >= uint64(filter.FromBlock) && entry.BlockNumber <= uint64(filter.ToBlock) {
			result = append(result, entry)
		}
	}
	return result
}
