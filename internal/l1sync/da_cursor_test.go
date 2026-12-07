package l1sync

import (
	"errors"
	"math/big"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func TestSettlementDAScanRestartAndReorg(t *testing.T) {
	t.Parallel()
	var chain []*types.Header
	var parent common.Hash
	for h := range uint64(8) {
		header := &types.Header{Number: new(big.Int).SetUint64(h), Difficulty: new(big.Int), ParentHash: parent}
		chain = append(chain, header)
		parent = header.Hash()
	}
	var route route
	route.FromBlock, route.Address = 1, common.Address{2}
	manifest := da.BatchManifest{StartHeight: 1, EndHeight: 1, BlobVersionedHashes: []common.Hash{{3}}}
	id, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := manifest.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	registration, err := manifestLogArgs.Pack(raw)
	if err != nil {
		t.Fatal(err)
	}
	publication, err := publicationLogArgs.Pack(uint32(0), manifest.BlobVersionedHashes)
	if err != nil {
		t.Fatal(err)
	}
	pair := testL1Pair{chain: chain, logs: []types.Log{
		{Address: route.Address, Topics: []common.Hash{batchRegistered, id}, Data: registration, BlockNumber: 4, BlockHash: chain[4].Hash()},
		{Address: route.Address, Topics: []common.Hash{daPublished, id, {4}}, Data: publication, BlockNumber: 5, BlockHash: chain[5].Hash()},
	}}
	_, el := pair.endpoints(t)
	dir := t.TempDir()
	scan := openTestDAScan(t, dir)
	anchor := l1source.Anchor{Number: 3, Execution: chain[3].Hash()}
	if err := scan.seed(anchor); err != nil {
		t.Fatal(err)
	}
	if err := scan.through(t.Context(), el, route, point(chain[4])); err != nil {
		t.Fatal(err)
	}
	if err := scan.db.Close(); err != nil {
		t.Fatal(err)
	}
	scan = openTestDAScan(t, dir)
	if err := scan.restore(route); err != nil {
		t.Fatal(err)
	}
	// A newer finalized L1 observation must not move the saved scan origin.
	if err := scan.seed(l1source.Anchor{Number: 6, Execution: chain[6].Hash()}); err != nil {
		t.Fatal(err)
	}
	if err := scan.through(t.Context(), el, route, point(chain[6])); err != nil {
		t.Fatal(err)
	}

	// Replace the last window on L1, leaving the first window canonical.
	fork := types.CopyHeader(chain[6])
	fork.Extra = []byte{1}
	pair.mu.Lock()
	pair.chain[6] = fork
	pair.mu.Unlock()
	if err := scan.rewind(t.Context(), route, point(fork), el); err != nil {
		t.Fatal(err)
	}
	if got := scan.tip(); got != point(chain[4]) {
		t.Fatalf("cursor after reorg: %v", got)
	}
	if err := scan.through(t.Context(), el, route, point(fork)); err != nil {
		t.Fatal(err)
	}
	pair.mu.Lock()
	ranges := slices.Clone(pair.filters)
	pair.mu.Unlock()
	if want := [][2]uint64{{3, 4}, {5, 6}, {5, 6}}; !slices.Equal(ranges, want) {
		t.Fatalf("scanned %v, want %v", ranges, want)
	}
	if got := scan.tip(); got != point(fork) {
		t.Fatalf("cursor after replaying the winning suffix: %v", got)
	}
	if b := scan.items[id]; b == nil || len(b.publications) != 1 || b.publications[0].BlockHash != chain[5].Hash() {
		t.Fatalf("restart and reorg must retain the earlier registration and replay its publication once: %+v", b)
	}
}

func TestSettlementDARetentionPreservesVerifiedPrefix(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	scan := openTestDAScan(t, dir)
	now := time.Unix(2_000_000, 0)
	at := func(n uint64) l1Point { return l1Point{n, word(n)} }
	var route route
	route.Address[0] = 1
	route.FromBlock = 1
	if err := scan.seed(l1source.Anchor{Number: 1, Execution: at(1).Hash}); err != nil {
		t.Fatal(err)
	}
	for _, window := range []daWindow{
		{From: 1, End: at(1), Seen: now.Add(-l1source.DefaultRetention - time.Second)},
		{From: 2, End: at(2), Seen: now.Add(-l1source.DefaultRetention)},
		{From: 3, End: at(3), Seen: now},
	} {
		if err := scan.append(route, window); err != nil {
			t.Fatal(err)
		}
	}
	l2 := protocol.Head{H: 1, BlockID: common.Hash{7}}
	evidence := daEvidence{
		BatchID: common.Hash{2}, Registration: l1Event{at(1), common.Hash{3}, 4},
		Publications: []l1Event{{at(1), common.Hash{3}, 5}},
	}
	batch := verifiedBatch{Head: l2, daEvidence: evidence}
	tentative := verifiedBatch{
		protocol.Head{H: 2, BlockID: common.Hash{8}},
		daEvidence{Registration: l1Event{l1Point: at(3)}, Publications: []l1Event{{l1Point: at(3)}}},
	}
	if err := scan.retain(route, at(2), []verifiedBatch{batch, tentative}, now, l1source.DefaultRetention); err != nil {
		t.Fatal(err)
	}
	if err := scan.db.Close(); err != nil {
		t.Fatal(err)
	}
	scan = openTestDAScan(t, dir)
	if err := scan.restore(route); err != nil {
		t.Fatal(err)
	}
	if len(scan.windows) != 2 || scan.windows[0].End != at(2) || scan.tip() != at(3) || scan.cursor.Floor != at(1) {
		t.Fatalf("retained windows or cursor differ: %+v, %+v", scan.windows, scan.cursor)
	}
	if scan.cursor.Prefix == nil || *scan.cursor.Prefix != l2 || scan.cursor.PrefixAt != at(2) || !reflect.DeepEqual(scan.cursor.PrefixEvidence, &evidence) ||
		len(scan.cursor.Tentative) != 1 || !reflect.DeepEqual(scan.cursor.Tentative[0], tentative) {
		t.Fatalf("pruning changed the proven L2 prefix: %+v", scan.cursor)
	}
	if err := scan.retain(route, at(2), nil, now.Add(2*l1source.DefaultRetention), l1source.DefaultRetention); err != nil {
		t.Fatal(err)
	}
	if len(scan.windows) != 1 || scan.windows[0].End != at(3) || scan.cursor.Floor != at(2) {
		t.Fatalf("unfinalized rollback window was pruned: %+v, %+v", scan.windows, scan.cursor)
	}
}

func TestSettlementDALateBatchDoesNotCreatePrefix(t *testing.T) {
	t.Parallel()
	id := common.Hash{9}
	s := Sync{scan: daScan{items: map[common.Hash]*batch{id: {
		id: id, manifest: da.BatchManifest{StartHeight: 9, EndHeight: 10},
	}}}}
	h, next, lineage, err := s.derive(t.Context(), l1LogReader{}, l1Point{Number: 100, Hash: word(100)})
	if err != nil || h != nil || next.Height != 1 || len(lineage) != 0 {
		t.Fatalf("late publication created an L2 prefix: %+v, %+v, %v", h, next, err)
	}
}

func openTestDAScan(t *testing.T, dir string) daScan {
	t.Helper()
	db, err := pebble.New(dir, 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return daScan{db: db}
}

func TestSettlementDASafeChangesDuringPoll(t *testing.T) {
	t.Parallel()
	header := func(n int64, parent common.Hash, fork byte) *types.Header {
		return &types.Header{Number: big.NewInt(n), Difficulty: new(big.Int), ParentHash: parent, Extra: []byte{fork}}
	}
	genesis := header(0, common.Hash{}, 0)
	old := header(1, genesis.Hash(), 1)
	winner := header(1, genesis.Hash(), 2)
	newSafe := header(2, winner.Hash(), 2)
	left := testL1Pair{chain: []*types.Header{genesis, old}, version: "fulu", beaconHash: old.Hash(), beaconSlot: 1}
	right := testL1Pair{chain: []*types.Header{genesis, old}, version: "fulu", beaconHash: old.Hash(), beaconSlot: 1}
	// Both references change branches as the client samples the next CL Safe view.
	switchBranch := func(p *testL1Pair) {
		p.chain = []*types.Header{genesis, winner, newSafe}
		p.beaconHash = newSafe.Hash()
		p.onGenesis = nil
	}
	left.onGenesis = func() { switchBranch(&left) }
	right.onGenesis = func() { switchBranch(&right) }
	a, el0 := left.endpoints(t)
	b, el1 := right.endpoints(t)
	n := openTestDAHistory(t)
	scan := openTestDAScan(t, t.TempDir())
	orphan := protocol.Head{H: 1, BlockID: common.Hash{4}}
	scan.cursor.Tentative = []verifiedBatch{{orphan, daEvidence{Registration: l1Event{l1Point: point(old)}}}}
	s := Sync{primary: a, independent: b, scan: scan, daView: point(old), node: n,
		authority: l1source.Authority{Genesis: genesis.Hash(), GloasEpoch: 2, Preset: l1source.Minimal}}
	s.authority.BeaconGenesis.Time, s.authority.BeaconGenesis.Validators = 10, common.Hash{42}
	s.view = protocol.SettlementView{Network: n.RouteAuthority().Instance, Genesis: n.Head().BlockID, Instance: common.Hash{5}}
	h, err := s.prepareDAView(t.Context(), el0, el1, l1source.Anchor{Execution: genesis.Hash()})
	if err != nil || h.Hash() != newSafe.Hash() {
		t.Fatalf("winning Safe view: %v, %v", h, err)
	}
	if len(s.scan.cursor.Tentative) != 0 {
		t.Fatal("orphaned DA prefix survived a reorg during Safe sampling")
	}

	// A reorg observed at publication time must also revoke the old RPC view
	// even when the newly proposed coverage contains an orphaned event.
	oldAt := point(old)
	if err := s.setDA(oldAt, nil, &protocol.DARecovery{SafeView: oldAt.Hash, Next: protocol.DABlocker{Height: 1}}); err != nil {
		t.Fatal(err)
	}
	lineage := []verifiedBatch{{orphan, daEvidence{Registration: l1Event{l1Point: oldAt}}}}
	if err := s.confirmDAView(t.Context(), el0, el1, l1source.Anchor{Execution: genesis.Hash()}, oldAt, lineage); !errors.Is(err, l1source.ErrReferencePending) {
		t.Fatalf("confirming orphaned DA must wait for the winning view: %v", err)
	}
	view, err := n.History().SettlementView()
	if err != nil || view.OfficialDARecovery != nil {
		t.Fatalf("orphaned DA progress remained visible: %+v, %v", view.OfficialDARecovery, err)
	}
}

func openTestDAHistory(t *testing.T) *node.Node {
	t.Helper()
	image, err := genesis.BuildApproved("../../spec/genesis", "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := image.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.Close() })
	return n
}

func TestSettlementDAKeepsLiveBatchAcrossRetention(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	scan := openTestDAScan(t, dir)
	var r route
	r.Address, r.FromBlock = common.Address{5}, 1
	now := time.Unix(2_000_000, 0)
	old, recent := l1Point{1, word(1)}, l1Point{2, word(2)}
	if err := scan.seed(l1source.Anchor{Number: old.Number, Execution: old.Hash}); err != nil {
		t.Fatal(err)
	}
	manifest := da.BatchManifest{StartHeight: 1, EndHeight: 1, BlobVersionedHashes: []common.Hash{{1}, {2}}}
	id, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := manifest.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	registration, err := manifestLogArgs.Pack(raw)
	if err != nil {
		t.Fatal(err)
	}
	log := func(at l1Point, topics []common.Hash, data []byte) types.Log {
		return types.Log{Address: r.Address, Topics: topics, Data: data, BlockNumber: at.Number, BlockHash: at.Hash}
	}
	pub := func(at l1Point, index uint32) types.Log {
		data, err := publicationLogArgs.Pack(index, manifest.BlobVersionedHashes[index:index+1])
		if err != nil {
			t.Fatal(err)
		}
		return log(at, []common.Hash{daPublished, id, word(uint64(index) + 3)}, data)
	}
	windows := []daWindow{
		{From: 1, End: old, Seen: now.Add(-l1source.DefaultRetention - time.Second), Logs: []types.Log{log(old, []common.Hash{batchRegistered, id}, registration), pub(old, 0)}},
		{From: 2, End: recent, Seen: now, Logs: []types.Log{pub(recent, 1)}},
	}
	for _, window := range windows {
		if err := scan.append(r, window); err != nil {
			t.Fatal(err)
		}
	}
	if err := scan.retain(r, old, nil, now, l1source.DefaultRetention); err != nil {
		t.Fatal(err)
	}
	if err := scan.db.Close(); err != nil {
		t.Fatal(err)
	}
	scan = openTestDAScan(t, dir)
	if err := scan.restore(r); err != nil {
		t.Fatal(err)
	}
	b := scan.items[id]
	if len(scan.windows) != 1 || b == nil || len(b.publications) != 2 {
		t.Fatalf("pruning lost registration or carrier needed by a retained publication: windows=%d batch=%+v", len(scan.windows), b)
	}
	verified := verifiedBatch{
		protocol.Head{H: 1, BlockID: common.Hash{6}},
		daEvidence{
			BatchID: id, Registration: eventPoint(windows[0].Logs[0]),
			Publications: []l1Event{eventPoint(windows[0].Logs[1]), eventPoint(windows[1].Logs[0])},
		},
	}
	if err := scan.retain(r, recent, []verifiedBatch{verified}, now, l1source.DefaultRetention); err != nil {
		t.Fatal(err)
	}
	if len(scan.cursor.Dependencies) != 0 || scan.cursor.Prefix == nil || *scan.cursor.Prefix != verified.Head {
		t.Fatalf("finalized coverage should compact the verified head and release the old dependency logs: %+v", scan.cursor)
	}
}

func TestSettlementDAMissingNextBatchEvidenceKeepsPrefix(t *testing.T) {
	t.Parallel()
	pair := testL1Pair{chain: []*types.Header{{Number: common.Big0, Difficulty: common.Big0}}}
	_, el := pair.endpoints(t)
	id := common.Hash{3}
	prefix := protocol.Head{H: 1, BlockID: common.Hash{4}}
	s := Sync{scan: daScan{
		cursor: daCursor{Prefix: &prefix},
		items: map[common.Hash]*batch{id: {
			id: id, manifest: da.BatchManifest{StartHeight: 2, EndHeight: 2},
			registration: types.Log{BlockNumber: 1, BlockHash: common.Hash{5}},
		}},
	}}
	logs := l1LogReader{el, make(map[common.Hash]executionBlock)}
	head, next, lineage, err := s.derive(t.Context(), logs, l1Point{Number: 2, Hash: word(2)})
	if err == nil || head == nil || *head != prefix || next.Height != 2 || next.Reason != dataUnavailable || len(lineage) != 0 {
		t.Fatalf("failed receipt lookup must retain the proven view: %+v, %+v, %+v, %v", head, next, lineage, err)
	}
}
