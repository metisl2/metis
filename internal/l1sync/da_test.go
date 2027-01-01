package l1sync

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func TestDAPublicationProof(t *testing.T) {
	r := checkpoint.AcceptedRoute{Address: common.Address{1}, ProxyCodeHash: word(2), Network: word(3), Instance: word(4)}
	ids := []common.Hash{common.HexToHash("0xcef839b44b8a6350fceae4c95f856a04608a64c5db6a2e789de26aeafb7fd5c9"), word(42)}
	slots := checkpoint.PublicationProofSlots(ids)
	// cast index bytes32 <pair/public.bin[64:96]> 10
	key := common.HexToHash("0x59117008ebd65e81b3fe3f3b66b0a375c5494ee2df23792c720ace2012f84a67")
	if len(slots) != 4 || slots[2] != key {
		t.Fatal(slots)
	}
	words := map[common.Hash]common.Hash{word(5): r.Network, word(6): r.Instance, key: word(3)}
	root, p := proxyOpening(t, r.Address, r.ProxyCodeHash, words, slots)
	slices.Reverse(p.StorageProof)
	got, err := checkpoint.VerifyPublicationsAt(root, r, ids, p)
	if err != nil || len(got) != 2 || got[ids[0]] != word(3) || got[ids[1]] != word(0) {
		t.Fatal(got, err)
	}
	for _, field := range []*common.Hash{&root, &r.ProxyCodeHash, &r.Network, &r.Instance, &p.StorageProof[0].Key} {
		field[0] ^= 1
		if _, err := checkpoint.VerifyPublicationsAt(root, r, ids, p); err == nil {
			t.Fatal("accepted wrong root, identity or slot")
		}
		field[0] ^= 1
	}
	missing := p
	missing.StorageProof = p.StorageProof[1:]
	if _, err := checkpoint.VerifyPublicationsAt(root, r, ids, missing); err == nil {
		t.Fatal("interpreted missing key as a proved zero")
	}
	p.StorageProof[1].Proof[0][0] ^= 1
	if _, err := checkpoint.VerifyPublicationsAt(root, r, ids, p); err == nil {
		t.Fatal("accepted damaged MPT opening")
	}
}

func TestDAIntervalUnion(t *testing.T) {
	for _, test := range []struct {
		ranges [][2]uint64
		want   uint64
	}{
		{[][2]uint64{{81, 150}, {1, 100}}, 150},
		{[][2]uint64{{61, 150}, {1, 100}, {1, 60}}, 150},
		{[][2]uint64{{201, 300}, {1, 100}}, 100},
		{[][2]uint64{{201, 300}, {101, 200}, {1, 100}}, 300},
	} {
		x := daIndex{pending: map[common.Hash]*daCandidate{}, dirty: map[common.Hash]bool{}}
		for _, r := range test.ranges {
			x.pending[word(r[1])] = &daCandidate{Manifest: da.BatchManifest{StartHeight: r[0], EndHeight: r[1]}, Matched: true, Tail: protocol.Head{H: r[1]}}
			x.matched++
		}
		x.merge()
		if x.prefix.Head.H != test.want || (test.want == 100) != (x.matched == 1) {
			t.Fatal(test, x.prefix, x.matched)
		}
	}
}

func daTestSync(t *testing.T, n *node.Node, image *genesis.Image, db *pebble.Database, instance common.Hash) *Sync {
	t.Helper()
	s := &Sync{node: n, db: db, openHistory: func() (*node.History, func()) { return n.History(), func() {} },
		view: protocol.SettlementFacts{Network: image.NetworkInstanceID(), Instance: instance, Genesis: image.Commitments.GenesisBlockID, DATracking: true}}
	s.route.Network, s.route.Instance, s.route.Address, s.route.ProxyCodeHash, s.route.FromBlock = s.view.Network, instance, common.Address{3}, word(4), 1
	s.da.schedule = image.Schedule
	if err := s.publish(func(*protocol.SettlementFacts) {}); err != nil {
		t.Fatal(err)
	}
	if err := s.restoreDA(); err != nil {
		t.Fatal(err)
	}
	return s
}

func daTestDB(t *testing.T) *pebble.Database {
	t.Helper()
	db, err := pebble.New(t.TempDir(), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func daManifest(t *testing.T, s *Sync, start, end uint64) da.BatchManifest {
	t.Helper()
	m, err := da.SummarizeReplayRange(start, end, s.node.History().Records().InstalledReplay, s.da.schedule)
	if err != nil {
		t.Fatal(err)
	}
	m.EncodedLength, m.BlobHashesRoot = 1, word(123)
	return m
}

type unavailablePublisher struct{ *node.Node }

func (unavailablePublisher) PublishSettlement(protocol.SettlementFacts) error {
	return errors.New("installed history temporarily unavailable")
}

func TestDARetry(t *testing.T) {
	for _, mode := range []string{"scan", "repair", "proof"} {
		t.Run(mode, func(t *testing.T) {
			var seconds, calls atomic.Int64
			clock := func() time.Time { return time.Unix(seconds.Load(), 0) }
			pair := &testL1Pair{rpcReply: func(testRPCRequest) (any, bool) {
				calls.Add(1)
				seconds.Add(20)
				if mode == "repair" {
					return []types.Log{}, true
				}
				return "unavailable", true
			}}
			s := new(Sync)
			s.primary, _ = pair.endpoints(t)
			s.independent, _ = pair.endpoints(t)
			x := &daIndex{pending: make(map[common.Hash]*daCandidate), dirty: make(map[common.Hash]bool)}
			s.da.index = x
			turn := func() {
				s.scanDA(t.Context(), 1, publication.Point{Number: 100, Hash: word(33)}, mode == "repair", clock)
			}
			expected := int64(2)
			switch mode {
			case "repair":
				expected = 1
			case "proof":
				x.pending[word(1)] = &daCandidate{Check: true, Manifest: da.BatchManifest{StartHeight: 1, EndHeight: 1}}
				x.proofs = []common.Hash{word(1)}
				turn = func() {
					s.proveDA(t.Context(), l1source.Anchor{Number: 100, Execution: word(33)}, clock)
				}
			}
			turn()
			clear(x.dirty)
			for i, delay := range []int64{6, 12, 24, 48, 96, 192, 300, 300} {
				seconds.Add(delay - 1)
				turn()
				if calls.Load() != int64(i+1)*expected {
					t.Fatal("retried before completion plus backoff", delay, calls.Load())
				}
				seconds.Add(1)
				turn()
				if calls.Load() != int64(i+2)*expected || len(x.dirty) != 0 {
					t.Fatal("retry skipped or rewrote unchanged candidate", delay, calls.Load())
				}
			}
		})
	}
}

func TestDAFinalizedSync(t *testing.T) {
	dir := t.TempDir()
	testarchive.Extract(t, "../../spec/testvectors/source-history.tar.gz", dir)
	image, err := genesis.BuildApproved(dir, "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	installed := func(t *testing.T, height uint64) *node.Node {
		t.Helper()
		db := t.TempDir()
		if err := image.Install(db); err != nil {
			t.Fatal(err)
		}
		n, err := node.OpenNode(db, image)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		if err := n.ReplayDirectory(t.Context(), dir, height, nil); err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := installed(t, 5)
	db := daTestDB(t)
	instance := word(2)
	s := daTestSync(t, n, image, db, instance)
	pub, err := n.History().InstalledPublication(2)
	if err != nil {
		t.Fatal(err)
	}
	// In source-history H1 publishes #25 over Genesis #1. The H2
	// CL-only Open proposes #32 but inherits the H1 publication.
	if pub.ExecutionNumber != 25 || pub.Head.E != 1 {
		t.Fatalf("wrong inherited publication: %+v", pub)
	}
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	target := l1source.Anchor{Number: pub.ExecutionNumber + 2*publication.LogWindow + 55, Execution: word(90)}
	first, tail := daManifest(t, s, 1, 2), daManifest(t, s, 3, 5)
	first.EncodedLength = 8*da.BlobCapacity + 1
	for _, change := range []func(*da.BatchManifest){
		func(m *da.BatchManifest) { m.ParentBlockID[0] ^= 1 },
		func(m *da.BatchManifest) { m.LastBlockID[0] ^= 1 },
		func(m *da.BatchManifest) { m.ReplayCommitment[0] ^= 1 },
		func(m *da.BatchManifest) { m.AuthListCommitment[0] ^= 1 },
		func(m *da.BatchManifest) { m.StartExecutionTime-- },
		func(m *da.BatchManifest) { m.EndExecutionTime++ },
	} {
		bad := first
		change(&bad)
		if ok, wait, err := s.matchCandidate(t.Context(), &daCandidate{Manifest: bad}); ok || wait || err != nil {
			t.Fatalf("expected exclusion of mismatching publication %+v: %v %v %v", bad, ok, wait, err)
		}
	}
	id1, _ := first.ID()
	id2, _ := tail.ID()
	registered := func(m da.BatchManifest, block uint64) types.Log {
		id, _ := m.ID()
		raw, _ := m.ABIEncode()
		data := raw
		return types.Log{Address: s.route.Address, BlockNumber: block, Topics: []common.Hash{publication.BatchRegistered, id}, Data: data}
	}
	t.Run("reopen pending Batch", func(t *testing.T) {
		// A valid tail alone cannot bind the interior. Preserve the verified
		// bitmap, then require a fresh local match before closing the gap.
		store := daTestDB(t)
		local := installed(t, 5)
		worker := daTestSync(t, local, image, store, instance)
		bad := tail
		bad.AuthListCommitment[0] ^= 1
		id, err := bad.ID()
		if err != nil {
			t.Fatal(err)
		}
		proof := publication.Point{Number: 100, Hash: word(5)}
		x := worker.da.index
		x.pending[id] = &daCandidate{Manifest: bad, Matched: true, Tail: local.Head(), Proof: proof}
		x.dirty[id] = true
		if err := worker.commitDA(); err != nil {
			t.Fatal(err)
		}
		worker = daTestSync(t, local, image, store, instance)
		x = worker.da.index
		if c := x.pending[id]; c == nil || c.Proof != proof || c.Matched {
			t.Fatal("pending publication lost or admitted before matching")
		}
		if worker.matchDA(t.Context(), local.Head().H) || x.pending[id] != nil || x.prefix.Head.H != 0 {
			t.Fatal("restored tail authenticated different Batch obligations")
		}
	})
	t.Run("saved Accepted selector", func(t *testing.T) {
		local := installed(t, 5)
		worker := daTestSync(t, local, image, daTestDB(t), instance)
		if err := worker.publish(func(v *protocol.SettlementFacts) {
			v.Finalized, v.FinalizedID = new(local.Head().BlockAnchor()), word(10)
		}); err != nil {
			t.Fatal(err)
		}
		x := worker.da.index
		x.prefix.Head, x.prefix.AcceptedID = local.Head(), word(11)
		if err := worker.commitDA(); err != nil {
			t.Fatal(err)
		}
		if err := worker.loadDA(); err != nil || worker.da.index.prefix.Head.H != 0 || local.Halted() {
			t.Fatal("saved AcceptedID supplied authority for the wrong prefix", err)
		}
		x = worker.da.index
		x.prefix.Head, x.prefix.AcceptedID = local.Head(), word(10)
		if err := worker.commitDA(); err != nil {
			t.Fatal(err)
		}
		if err := worker.loadDA(); err != nil || worker.da.index.prefix != x.prefix {
			t.Fatal("lost the authenticated prefix", err)
		}
	})
	t.Run("unknown tail before registration", func(t *testing.T) {
		worker := daTestSync(t, n, image, daTestDB(t), instance)
		x := worker.da.index
		hashes := make([]common.Hash, 12)
		for i := range hashes {
			hashes[i] = common.Hash{1, byte(i)}
		}
		for _, total := range []int{6, 9, 12} {
			manifest := first
			manifest.EncodedLength = uint64(total) * da.BlobCapacity
			manifest.BlobHashesRoot = da.BlobHashRoot(hashes[:total])
			reg := registered(manifest, 120)
			id := reg.Topics[1]
			hint := types.Log{Address: s.route.Address, BlockNumber: 122, Topics: []common.Hash{publication.DAPublished, id}, Data: word(1).Bytes()}
			worker.discoverDA(t.Context(), hint)
			if x.missing != 1 || x.pending[id] == nil || x.pending[id].Check || x.pending[id].Manifest.StartHeight != 0 {
				t.Fatal("unbound publication granted evidence", total)
			}
			worker.discoverDA(t.Context(), reg)
			if x.missing != 0 || !x.pending[id].Check || x.pending[id].Manifest != manifest {
				t.Fatal("missing registration", total)
			}
			b, err := publication.ParseRegistered(reg, worker.route)
			if err != nil {
				t.Fatal(err)
			}
			offset, count, err := b.PublicationSlice(hint)
			if total == 6 {
				if err == nil {
					t.Fatal("accepted group 1 for six Blobs")
				}
				hint.BlockNumber++
				worker.discoverDA(t.Context(), hint)
				if x.pending[id].HintBlock != 122 {
					t.Fatal("out of bounds hint refreshed discovery")
				}
				continue
			}
			if err != nil || offset != 6 || count != total-6 {
				t.Fatal(total, offset, count, err)
			}
			lead := types.Log{BlockNumber: 121, Topics: hint.Topics, Data: word(0).Bytes()}
			member := publication.Member{Register: reg, Blobs: []types.Log{lead, hint}}
			carriers := map[publication.Event]publication.Carrier{publication.EventPoint(lead): {Hashes: hashes[:6]}, publication.EventPoint(hint): {Hashes: hashes[6:9]}}
			accept := types.Log{BlockNumber: 123}
			_, _, err = b.VerifyCoverage(member, accept, carriers)
			if (err == nil) != (total == 9) {
				t.Fatal("three-Blob tail", total, err)
			}
			if total == 12 {
				carriers[publication.EventPoint(hint)] = publication.Carrier{Hashes: hashes[6:]}
				if _, _, err = b.VerifyCoverage(member, accept, carriers); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	group := word(1).Bytes()
	event := types.Log{Address: s.route.Address, BlockNumber: pub.ExecutionNumber + 1, Topics: []common.Hash{publication.DAPublished, id1}, Data: group}
	slots := checkpoint.PublicationProofSlots([]common.Hash{id1, id2})
	words := map[common.Hash]common.Hash{word(5): s.route.Network, word(6): instance, slots[2]: word(448), slots[3]: word(1)}
	var p checkpoint.AccountOpening
	target.State, p = proxyOpening(t, s.route.Address, s.route.ProxyCodeHash, words, slots)
	split := true
	reply := func(req testRPCRequest) (any, bool) {
		if req.Method != "eth_getProof" {
			return nil, false
		}
		var at rpc.BlockNumberOrHash
		if err := json.Unmarshal(req.Params[2], &at); err != nil || !at.RequireCanonical || at.BlockHash == nil || *at.BlockHash != target.Execution {
			t.Error("proof not pinned to finalized execution")
		}
		var keys []common.Hash
		if err := json.Unmarshal(req.Params[1], &keys); err != nil {
			t.Error(err)
		}
		if split && len(keys) > 3 {
			bad := p
			bad.StorageProof = bad.StorageProof[:3]
			return bad, true
		}
		return p, true
	}
	t.Run("limited forward and repair windows across restart", func(t *testing.T) {
		local, store := n, daTestDB(t)
		hint := event
		hint.BlockNumber = 1200
		primary := &testL1Pair{logs: []types.Log{hint}, logLimit: 1000, limitError: "exceed maximum block range 1000"}
		other := &testL1Pair{logs: []types.Log{registered(first, 1100)}, logLimit: 1000, limitError: "Log response size exceeded"}
		left, _ := primary.endpoints(t)
		right, _ := other.endpoints(t)
		open := func() *Sync {
			worker := daTestSync(t, local, image, store, instance)
			worker.primary, worker.independent = left, right
			return worker
		}
		worker := open()
		anchor := l1source.Anchor{Number: 3000, Execution: word(70)}
		step := func() {
			t.Helper()
			if err := worker.advanceDA(t.Context(), anchor, clock); err != nil {
				t.Fatal(err)
			}
		}
		step()
		v := worker.DAStatus()
		if v.Scan == 0 || v.Scan > 1000 {
			t.Fatal(v, primary.filters)
		}
		for worker.DAStatus().Scan < hint.BlockNumber {
			prev := worker.DAStatus().Scan
			step()
			if worker.DAStatus().Scan <= prev {
				t.Fatal("stalled before hint")
			}
		}
		repair := worker.da.index.work.Repair
		if repair.Through != v.Scan || repair.Lookup != id1 || repair.Target.Number != 3000 {
			t.Fatal(v, repair, primary.filters, other.filters)
		}
		worker = open()
		anchor.Number, anchor.Execution = 3200, word(71)
		for range 10 {
			prev := worker.DAStatus().Scan
			step()
			if worker.DAStatus().Scan == anchor.Number && worker.da.index.work.Repair == (daScan{}) {
				break
			}
			if prev < anchor.Number && worker.DAStatus().Scan <= prev {
				t.Fatal("forward scan stalled", worker.DAStatus())
			}
		}
		if worker.DAStatus().Scan != anchor.Number || worker.da.index.work.Repair != (daScan{}) ||
			worker.da.index.pending[id1] == nil || worker.da.index.pending[id1].Manifest != first {
			t.Fatal("failed to recover registration", worker.DAStatus(), primary.filters, other.filters)
		}
		for _, pair := range []*testL1Pair{primary, other} {
			if pair.filters[0] != [2]uint64{1, publication.LogWindow} || !slices.Contains(pair.filters, [2]uint64{1, v.Scan}) {
				t.Fatal(pair.filters)
			}
		}
		if other.filters[len(other.filters)-1][1] != 3000 {
			t.Fatal("repair target moved", other.filters)
		}
	})
	t.Run("retire only authenticated absent registrations", func(t *testing.T) {
		local, store := n, daTestDB(t)
		worker := daTestSync(t, local, image, store, instance)
		keys := checkpoint.PublicationProofSlots([]common.Hash{id1})
		root, opening := proxyOpening(t, s.route.Address, s.route.ProxyCodeHash, map[common.Hash]common.Hash{word(5): s.route.Network, word(6): instance}, keys)
		source := func(proof checkpoint.AccountOpening) l1source.Reference {
			pair := &testL1Pair{logs: []types.Log{registered(first, 150)}, rpcReply: func(req testRPCRequest) (any, bool) { return proof, req.Method == "eth_getProof" }}
			ref, _ := pair.endpoints(t)
			return ref
		}
		anchor := l1source.Anchor{Number: 150, Execution: word(72), State: root}
		missing := opening
		missing.StorageProof = missing.StorageProof[:2]
		worker.primary = source(missing)
		if err := worker.advanceDA(t.Context(), anchor, clock); err != nil {
			t.Fatal(err)
		}
		if v := worker.DAStatus(); v.Pending != 1 || v.Errors["proof"] != 1 {
			t.Fatal(v)
		}
		worker = daTestSync(t, local, image, store, instance)
		worker.primary = source(opening)
		older := anchor
		older.Number--
		worker.proveDA(t.Context(), older, clock)
		if worker.da.index.pending[id1] == nil {
			t.Fatal("removed with an older anchor")
		}
		if err := worker.advanceDA(t.Context(), anchor, clock); err != nil {
			t.Fatal(err)
		}
		for _, w := range []*Sync{worker, daTestSync(t, local, image, store, instance)} {
			if v := w.DAStatus(); v.Pending != 0 || v.Scan != 150 || w.view.DAFinalized != nil {
				t.Fatal(v)
			}
		}
	})
	a := &testL1Pair{logs: []types.Log{event, registered(tail, event.BlockNumber+1)}, rpcReply: reply}
	b := &testL1Pair{logs: []types.Log{registered(first, event.BlockNumber), registered(tail, event.BlockNumber+1)}, rpcReply: reply}
	left, _ := a.endpoints(t)
	right, _ := b.endpoints(t)
	tick := func() {
		if err := s.advanceDA(t.Context(), target, clock); err != nil {
			t.Fatal(err)
		}
		now = now.Add(10 * time.Second)
	}
	// Both endpoints unavailable. Never skip a failed window.
	tick()
	if v := s.DAStatus(); v.Scan != 0 || v.LastSuccess != 0 || v.Errors["scan"] != 1 {
		t.Fatal(v)
	}
	s.primary, s.independent = left, right
	for s.DAStatus().Scan < target.Number {
		before := s.DAStatus().Scan
		tick()
		if s.DAStatus().Scan <= before {
			t.Fatal("stalled on a fixed target", s.DAStatus())
		}
	}
	if s.DAStatus().Errors["proof"] != 1 {
		t.Fatal("did not isolate the failed proof group", s.DAStatus())
	}
	split = false
	if a.filters[0] != [2]uint64{1, publication.LogWindow} || len(b.filters) == 0 {
		t.Fatal(a.filters, b.filters)
	}
	if v := s.DAStatus(); v.Matched != 1 || v.Pending != 2 || s.view.DAFinalized != nil {
		t.Fatalf("gap crossed or suffix lost: %+v", v)
	}
	// Restart before the gap is filled. A valid saved tail cannot
	// authorize a different history, nor should it require another proof.
	s = daTestSync(t, n, image, db, instance)
	s.primary, s.independent = left, right
	tick()
	if s.DAStatus().Matched != 1 || s.DAStatus().Pending != 2 {
		t.Fatal("lost pending intervals", s.DAStatus())
	}
	// Missing final event. Once the authenticated root changes the repair
	// must continue even when there will be no further local or L1 heads.
	words[slots[2]] = word(511)
	target.Number++
	target.Execution = word(91)
	target.State, p = proxyOpening(t, s.route.Address, s.route.ProxyCodeHash, words, slots)
	for range 12 {
		tick()
		if s.view.DAFinalized != nil {
			break
		}
	}
	if s.view.DAFinalized == nil || *s.view.DAFinalized != n.Head() || s.DAStatus().Pending != 0 {
		t.Fatal(s.DAStatus())
	}
	t.Run("repeat after registration falls below scan floor", func(t *testing.T) {
		old := event
		old.BlockNumber = target.Number + 1
		primary := &testL1Pair{logs: []types.Log{registered(first, event.BlockNumber), old}}
		other := &testL1Pair{logs: primary.logs}
		restored := daTestSync(t, n, image, db, instance)
		restored.primary, _ = primary.endpoints(t)
		restored.independent, _ = other.endpoints(t)
		checkpoint := l1source.Anchor{Number: old.BlockNumber, Execution: word(92)}
		for i := range 10 {
			if err := restored.advanceDA(t.Context(), checkpoint, func() time.Time { return now.Add(time.Duration(i) * 10 * time.Minute) }); err != nil {
				t.Fatal(err)
			}
		}
		if v := restored.DAStatus(); v.Pending != 0 || len(primary.filters) != 1 || len(other.filters) == 0 || other.filters[0][0] <= event.BlockNumber {
			t.Fatal("old publication kept repair active", v, primary.filters, other.filters)
		}
	})
	last := s.DAStatus().LastSuccess
	tick()
	if s.DAStatus().LastSuccess != last {
		t.Fatal("idle tick counted as success")
	}
	// No L1 access on restart. A rolled-back installation must discard the
	// cursor, not truncate a Batch that still ends at H5.
	s = daTestSync(t, n, image, db, instance)
	if s.view.DAFinalized == nil || *s.view.DAFinalized != n.Head() {
		t.Fatal("lost committed prefix")
	}
	if err := db.Delete([]byte(daWorkKey)); err != nil {
		t.Fatal(err)
	}
	s = daTestSync(t, n, image, db, instance)
	if s.view.DAFinalized == nil || *s.view.DAFinalized != n.Head() || s.DAStatus().Scan != 0 {
		t.Fatal("lost prefix or kept missing work cursor")
	}
	s.primary, s.independent = left, right
	tick()
	short := installed(t, 4)
	s = daTestSync(t, short, image, db, instance)
	if s.view.DAFinalized != nil || s.DAStatus().Scan != 0 {
		t.Fatal("retained stale prefix or cursor")
	}
	floor, err := short.Records().InstalledHeadAt(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.publish(func(v *protocol.SettlementFacts) { v.Finalized, v.FinalizedID = new(floor.BlockAnchor()), word(8) }); err != nil {
		t.Fatal(err)
	}
	before := len(b.filters)
	s.primary, s.independent = right, left
	tick()
	if len(b.filters) == before || b.filters[before][0] != pub.ExecutionNumber {
		t.Fatal("wrong inclusive scan start", pub.ExecutionNumber, b.filters)
	}
	if s.view.DAFinalized == nil || *s.view.DAFinalized != floor {
		t.Fatal("truncated H3-H5")
	}
	s.route.FromBlock = pub.ExecutionNumber + 1
	if _, start, err := s.daBase(); err != nil || start != pub.ExecutionNumber+1 {
		t.Fatal("ignored deployment lower bound", start, err)
	}
	s.route.FromBlock = 1
	if err := short.ReplayDirectory(t.Context(), dir, 5, nil); err != nil {
		t.Fatal(err)
	}
	// Deny the write that would expose H5. Retry the same pending commit
	// with a writable store and no further access to either EL.
	path := t.TempDir()
	tmp, err := pebble.New(path, 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	s.db, err = pebble.New(path, 16, 16, "", true)
	if err != nil {
		t.Fatal(err)
	}
	tick()
	if s.DAStatus().Errors["index"] != 1 || *s.view.DAFinalized != floor {
		t.Fatal("published uncommitted progress", s.DAStatus())
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s.db = db
	s.primary, s.independent = l1source.Reference{}, l1source.Reference{}
	tick()
	if s.view.DAFinalized == nil || *s.view.DAFinalized != n.Head() {
		t.Fatal("failed to resume after install", s.DAStatus())
	}

	t.Run("exact highest bit and silent omissions", func(t *testing.T) {
		local := installed(t, 2)
		worker := daTestSync(t, local, image, daTestDB(t), instance)
		shorter, largest := first, first
		shorter.EncodedLength = 255 * da.BlobCapacity
		largest.EncodedLength = 256 * da.BlobCapacity
		id255, _ := shorter.ID()
		id256, _ := largest.ID()
		keys := checkpoint.PublicationProofSlots([]common.Hash{id255, id256})
		var full common.Hash
		for i := range full {
			full[i] = 0xff
		}
		low := full
		low[0] = 0x7f
		values := map[common.Hash]common.Hash{word(5): s.route.Network, word(6): instance, keys[2]: full, keys[3]: low}
		anchor := l1source.Anchor{Number: 150, Execution: word(77)}
		step := func(elapsed time.Duration) {
			t.Helper()
			if err := worker.advanceDA(t.Context(), anchor, func() time.Time { return now.Add(elapsed) }); err != nil {
				t.Fatal(err)
			}
		}
		source := func(logs ...types.Log) l1source.Reference {
			root, opening := proxyOpening(t, s.route.Address, s.route.ProxyCodeHash, values, keys)
			anchor.State = root
			pair := &testL1Pair{logs: logs, rpcReply: func(req testRPCRequest) (any, bool) {
				return opening, req.Method == "eth_getProof"
			}}
			ref, _ := pair.endpoints(t)
			return ref
		}
		// Both ELs omit the registrations, including the targeted lookup.
		hint := types.Log{Address: s.route.Address, BlockNumber: 149, Topics: []common.Hash{publication.DAPublished, id256}, Data: group}
		worker.primary = source(hint)
		worker.independent = source()
		step(0)
		if v := worker.DAStatus(); v.Pending != 0 || v.Scan != 150 || worker.view.DAFinalized != nil {
			t.Fatal("empty search granted coverage or kept lookup active", v)
		}
		// A stalled prefix still repairs from the same frozen L1 target.
		worker.primary = source(registered(shorter, 145), registered(largest, 146), hint)
		step(time.Minute)
		if v := worker.DAStatus(); v.Pending != 2 || v.Errors["proof"] != 0 || worker.view.DAFinalized != nil {
			t.Fatal("accepted extra bit for 255 or missing bit for 256", v)
		}
		low[0] = 0x0f // 252 positions, missing only the last complete group.
		values[keys[3]] = low
		anchor.Number, anchor.Execution = 151, word(78)
		hint.BlockNumber, hint.Data = 151, word(42).Bytes()
		worker.primary = source(hint)
		step(61 * time.Second)
		if v := worker.DAStatus(); v.Pending != 2 || v.Errors["proof"] != 0 || worker.view.DAFinalized != nil {
			t.Fatal("incomplete 252-position publication advanced", v)
		}
		values[keys[3]] = full
		anchor.Number, anchor.Execution = 152, word(79)
		hint.BlockNumber = 152
		worker.primary = source(hint)
		step(62 * time.Second)
		if v := worker.DAStatus(); v.Pending != 0 || worker.view.DAFinalized == nil || *worker.view.DAFinalized != local.Head() {
			t.Fatal("failed to admit complete 256-position publication", v)
		}
	})

	t.Run("rollback with two complete Batches", func(t *testing.T) {
		local := installed(t, 4)
		recovered := daTestSync(t, local, image, db, instance)
		if recovered.DAStatus().Scan != 0 || recovered.view.DAFinalized != nil {
			t.Fatal("retained stale H5")
		}
		if err := recovered.publish(func(v *protocol.SettlementFacts) {
			v.Finalized, v.FinalizedID = new(floor.BlockAnchor()), word(8)
		}); err != nil {
			t.Fatal(err)
		}
		middle, last := daManifest(t, s, 3, 4), daManifest(t, s, 5, 5)
		a, _ := middle.ID()
		b, _ := last.ID()
		keys := checkpoint.PublicationProofSlots([]common.Hash{a, b})
		state, opening := proxyOpening(t, s.route.Address, s.route.ProxyCodeHash, map[common.Hash]common.Hash{
			word(5): s.route.Network, word(6): instance, keys[2]: word(1), keys[3]: word(1),
		}, keys)
		pair := &testL1Pair{logs: []types.Log{registered(middle, 150), registered(last, 151)}, rpcReply: func(req testRPCRequest) (any, bool) {
			return opening, req.Method == "eth_getProof"
		}}
		recovered.primary, _ = pair.endpoints(t)
		recovered.node = unavailablePublisher{local}
		fixed := l1source.Anchor{Number: 200, Execution: word(99), State: state}
		if err := recovered.advanceDA(t.Context(), fixed, clock); err != nil {
			t.Fatal(err)
		}
		view, err := local.History().SettlementView()
		if err != nil || view.DAFinalized == nil || *view.DAFinalized != floor || recovered.DAStatus().Errors["history"] != 1 {
			t.Fatal("published despite node failure", view, recovered.DAStatus(), err)
		}
		if status := recovered.DAStatus(); status.Scan != 200 || status.Pending != 1 {
			t.Fatal("lost durable scan progress after node publication failed", status)
		}
		recovered.node, recovered.primary = local, l1source.Reference{}
		newer := l1source.Anchor{Number: 201, Execution: word(100)}
		if err := recovered.advanceDA(t.Context(), newer, clock); err != nil {
			t.Fatal(err)
		}
		if v := recovered.DAStatus(); v.Pending != 1 || v.Scan != 200 || v.Errors["scan"] != 0 || recovered.view.DAFinalized == nil || *recovered.view.DAFinalized != local.Head() {
			t.Fatal("did not recover H4 offline", v)
		}
		if status := recovered.DAStatus(); status.Target != newer.Number || status.TargetHash != newer.Execution {
			t.Fatal("publication retry hid newer finalized observation", status)
		}
		reopened := daTestSync(t, local, image, db, instance)
		if reopened.view.DAFinalized == nil || *reopened.view.DAFinalized != local.Head() || reopened.DAStatus().Pending != 1 {
			t.Fatal("lost committed H4 or H5 work on restart")
		}
	})

	t.Run("one acceptance for two Batches", func(t *testing.T) {
		local := installed(t, 2)
		syncer := daTestSync(t, local, image, daTestDB(t), instance)
		tip := n.Head()
		commitment, err := (da.SettledManifests{first, tail}).ID()
		if err != nil {
			t.Fatal(err)
		}
		outbox, err := n.InstalledOutbox(tip)
		if err != nil {
			t.Fatal(err)
		}
		if err := syncer.publish(func(v *protocol.SettlementFacts) {
			v.Finalized, v.FinalizedID = new(tip.BlockAnchor()), word(55)
			v.FinalizedRecords = []protocol.FinalizedRange{{ID: word(55), Head: tip.BlockAnchor(), BatchCommitment: commitment, Outbox: &outbox}}
		}); err != nil {
			t.Fatal(err)
		}
		view, err := local.History().SettlementView()
		if err != nil || view.Finalized != nil || view.DAFinalized != nil {
			t.Fatal("inferred an intermediate Accepted endpoint", view, err)
		}
		syncer.primary, syncer.independent = right, left
		if err := syncer.advanceDA(t.Context(), target, clock); err != nil {
			t.Fatal(err)
		}
		view, err = local.History().SettlementView()
		if err != nil || view.Finalized != nil || view.DAFinalized == nil || *view.DAFinalized != local.Head() {
			t.Fatal("missing independent H2 coverage", view, err)
		}
		if err := local.ReplayDirectory(t.Context(), dir, 5, nil); err != nil {
			t.Fatal(err)
		}
		view, err = local.History().SettlementView()
		if err != nil || view.Finalized == nil || *view.Finalized != tip || view.DAFinalized == nil || *view.DAFinalized != tip {
			t.Fatal("H5 floor must apply before the next DA poll", view, err)
		}
		if got := local.History().PublishedDAHead(); got == nil || *got != tip {
			t.Fatal("metrics did not follow the installed floor", got)
		}
	})
}

func TestDAFinalizedSnapshot(t *testing.T) {
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires the imported H2 snapshot")
	}
	image, err := genesis.BuildApproved(os.Getenv("METIS_GENESIS_SOURCE_DIR"), "../../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"publication", "finalized"} {
		t.Run(mode, func(t *testing.T) {
			checkSnapshotGap(t, run, image, mode)
		})
	}
}

func checkSnapshotGap(t *testing.T, run string, image *genesis.Image, mode string) {
	n, err := node.OpenNode(filepath.Join(run, "da-recovered"), image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	v, err := n.History().SettlementView()
	if err != nil || v.DAFinalized != nil || v.Finalized == nil || v.Finalized.H != 2 || n.Head().H != 5 || n.Records().FirstRecord() != 3 {
		t.Fatal(v, err)
	}
	work := filepath.Dir(run)
	a, b, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.TempDir(), filepath.Join(work, "route.json"), "", image, n, n.L1CollectionArchive(), func() (*node.History, func()) { return n.History(), func() {} }, a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	enabled, err := n.History().SettlementView()
	if err != nil || enabled.DAFinalized == nil || *enabled.DAFinalized != *v.Finalized {
		t.Fatal("missing immediate snapshot floor", enabled, err)
	}
	// Inject only the authenticated publication results under test. The
	// live chain also contains a covering H3-5 Batch and a later acceptance.
	x := s.da.index
	add := func(m da.BatchManifest) {
		id, err := m.ID()
		if err != nil {
			t.Fatal(err)
		}
		x.pending[id] = &daCandidate{Manifest: m, Proof: publication.Point{Number: 42, Hash: word(42)}}
		x.history = append(x.history, id)
		x.dirty[id] = true
	}
	m := daManifest(t, s, 3, 3)
	if err := node.WithOfflineRecords(filepath.Join(run, "archive"), image, func(r chainview.Records) error {
		overlap, err := da.SummarizeReplayRange(1, 3, r.InstalledReplay, image.Schedule)
		if err != nil {
			return err
		}
		overlap.EncodedLength, overlap.BlobHashesRoot = 1, word(120)
		add(overlap)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	add(daManifest(t, s, 4, 5))
	check := func(finalized, head uint64, matched int) {
		t.Helper()
		if err := s.advanceDA(t.Context(), l1source.Anchor{}, time.Now); err != nil {
			t.Fatal(err)
		}
		v, err := n.History().SettlementView()
		if err != nil || v.Finalized == nil || v.Finalized.H != finalized || v.DAFinalized == nil || v.DAFinalized.H != head || s.DAStatus().Matched != matched {
			t.Fatal(v, s.DAStatus(), err)
		}
	}
	check(2, 2, 1)
	if mode == "publication" {
		add(m)
		check(2, 5, 0)
		return
	}
	h3, err := n.Records().InstalledHeadAt(3)
	if err != nil {
		t.Fatal(err)
	}
	outbox, err := n.InstalledOutbox(h3)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.publish(func(v *protocol.SettlementFacts) {
		v.Finalized, v.FinalizedID = new(h3.BlockAnchor()), word(55)
		v.FinalizedRecords = []protocol.FinalizedRange{{Head: h3.BlockAnchor(), ID: v.FinalizedID, Outbox: &outbox}}
	}); err != nil {
		t.Fatal(err)
	}
	check(3, 5, 0)
}

// A stalled prefix triggers a full sweep even when the only outstanding
// hint is a repeat whose registration predates the current scan floor.
func TestDAStalledRepair(t *testing.T) {
	s := new(Sync)
	s.route.Address = common.Address{3}
	x := &daIndex{pending: make(map[common.Hash]*daCandidate), dirty: make(map[common.Hash]bool)}
	s.da.index = x
	s.da.stalledSince = time.Unix(1, 0)
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	first := publication.Point{Number: publication.LogWindow + 100, Hash: word(7)}
	next := publication.Point{Number: first.Number + 1, Hash: word(8)}
	data := word(0).Bytes()
	repeat := func(at publication.Point) types.Log {
		return types.Log{Address: s.route.Address, BlockNumber: at.Number, Topics: []common.Hash{publication.DAPublished, at.Hash}, Data: data}
	}
	newer := repeat(next)
	original := repeat(first)
	original.Topics[1] = word(9)
	newer.Topics[1] = original.Topics[1]
	pair := &testL1Pair{logs: []types.Log{repeat(first), repeat(next), original, newer}}
	s.primary, _ = pair.endpoints(t)
	s.independent, _ = pair.endpoints(t)
	scan := func(target publication.Point, repair bool) {
		t.Helper()
		if !s.scanDA(t.Context(), 95, target, repair, clock) {
			t.Fatal("unexpected stalled scan", target, repair)
		}
	}
	scan(first, false)
	scan(first, false)
	scan(first, true)
	// While repair is in flight, the main cursor sees a newer publication.
	scan(next, false)
	if x.missing != 3 {
		t.Fatal("lost a lookup before completing its sweep", x.missing)
	}
	scan(next, true)
	if x.missing != 2 || x.pending[next.Hash] == nil || x.pending[first.Hash] != nil || x.pending[word(9)] == nil {
		t.Fatal("lost the new or refreshed hint above the repair target", x.missing)
	}
	now = now.Add(time.Minute)
	scan(next, true)
	scan(next, true)
	if len(x.pending) != 0 {
		t.Fatal("stale lookups remained pending on a fixed target", x.missing)
	}
}
