package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/storage"
)

func (n *Node) daPrice() uint64 {
	return n.round().DAPrice()
}

type priceStep struct {
	Signed     hexutil.Bytes
	WrongPrice hexutil.Bytes `json:",omitempty"`
	Transition json.RawMessage
}

type priceBatch struct {
	Manifest da.BatchManifest
	Stream   hexutil.Bytes
	Steps    []priceStep
}

// Produce every predecessor so the H100/E80 relationship, signatures and
// authenticated parent openings are independently replayable from Genesis.
func TestHistoricalDAPrice(t *testing.T) {
	source := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, source)
	if dir := os.Getenv("METIS_PRICE_QUERY_DIR"); dir != "" {
		isolatedReceipts(t, dir, image)
		return
	}
	dir, journal := t.TempDir(), t.TempDir()
	f := &requestHistory{t: t, n: installed(t, dir, image), replica: installed(t, t.TempDir(), image), val: validatorSigner(t, journal, 1), seq: sequencerSigner(t, t.TempDir(), 2), other: sequencerSigner(t, t.TempDir(), 3)}
	defer func() {
		if f.n != nil {
			_ = f.n.Close()
		}
		_ = f.replica.Close()
		_ = f.val.Close()
		_ = f.seq.Close()
		_ = f.other.Close()
	}()
	f.clock = testClock(f.n.head.Time)
	facts := l1source.ArchivedFacts{image.Anchor().Finality: image.Anchor()}
	fixtureFor(f.val).source, fixtureFor(f.seq).source, fixtureFor(f.other).source = facts, facts, facts
	stage := func(n *Node, name string) {
		t.Helper()
		h, err := jsonfile.Read[l1source.History](filepath.Join(source, name+".history.json"))
		if err != nil {
			t.Fatal(err)
		}
		anchor, err := h.Successor(image.SourceAuthority(), n.source.parent)
		if err != nil {
			t.Fatal(err)
		}
		facts[anchor.Finality] = anchor
		if err = n.StageHistory(&h); err != nil {
			t.Fatal(err)
		}
	}
	var history []priceStep
	var e80 common.Hash
	for h := 1; h <= 103; h++ {
		if h == 1 {
			stage(f.n, "1")
		}
		if h == 100 {
			stage(f.n, "2")
		}
		offer := consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1}}
		kind := protocol.Normal
		switch {
		case h >= 2 && h <= 21 || h == 101:
			f.clock = max(f.clock, testClock(f.n.native.Members[1].JailUntil))
			kind = protocol.NoReveal
			offer.Index, offer.Signer = 1, f.other
			offer.Deliver = func(ctx context.Context, s protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
				return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, s.Selection.RevealDeadline)
			}
		case h == 100:
			offer.Input.Transactions = [][]byte{originReader(t, f.n, f.other, 0), originReader(t, f.n, f.other, 1)}
		case h == 102:
			kind = protocol.InvalidPayload
			offer = f.committedCandidate(0, f.seq, []byte{0xff}, common.Hash{})
		}
		production := Production{Offers: []consensus.Offer{offer}}
		if h == 103 {
			production = Production{Pool: fixedSelection{transactions: [][]byte{originReader(t, f.n, f.other, 2)}}}
		}
		parent := f.n.Head()
		raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, production)
		if err != nil {
			t.Fatalf("H%d production: %v", h, err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil || protocol.CommitResult(r.Header.Kind) != kind || (r.Validator != nil) != (h == 103) || r.BuildContext().Parent != parent {
			t.Fatalf("H%d wrong result: %v", h, err)
		}
		step := priceStep{Signed: raw}
		if h >= 100 {
			want := uint64(13_941)
			if h == 100 {
				want = 35_499
			}
			if r.DAGasPrice != want {
				t.Fatalf("H%d price %d", h, r.DAGasPrice)
			}
			if err := f.val.Close(); err != nil {
				t.Fatal(err)
			}
			f.val = validatorSigner(t, journal, 1)
			fixtureFor(f.val).source = facts
			recovered, err := f.n.ResumeSignedResult(t.Context(), f.val)
			if err != nil || !bytes.Equal(raw, recovered) {
				t.Fatalf("H%d did not recover frozen result: %v", h, err)
			}
			step.WrongPrice = checkWrongPrice(t, f, r)
		}
		if err := f.n.Import(t.Context(), raw); err != nil {
			t.Fatalf("H%d: %v", h, err)
		}
		if h >= 100 {
			head := f.n.Head()
			if h == 100 {
				e80 = head.ExecutionHash
			}
			if f.n.source.parent.Number != 32 || h < 103 && (head.E != 80 || head.ExecutionHash != e80) || h == 103 && (head.E != 81 || head.ExecutionHash == e80) {
				t.Fatalf("wrong source or execution anchor %+v", head)
			}
			price, err := storage.NewExecution(f.n.el, f.n.cl).BlockDAPrice(e80)
			if err != nil || price != 35499 {
				t.Fatal("E80 price overwritten", price, err)
			}
			input, err := r.ReplayInputs()
			if err != nil {
				t.Fatal(err)
			}
			input.DAGasPrice++
			if _, err := f.n.History().TransitionWitness(t.Context(), &input); err == nil || !strings.Contains(err.Error(), "differs from installed history") {
				t.Fatal("changed price exported", err)
			}
			altered := *r
			altered.DAGasPrice++
			input.DAGasPrice--
			if err := f.n.History().verifyRecordRepresentation(&input, &altered); err == nil || !strings.Contains(err.Error(), "differs from installed") {
				t.Fatal("changed installed price", err)
			}
			t.Logf("H%d E%d kind=%d price=%d body=%s block=%s EL=%s", h, head.E, kind, r.DAGasPrice, r.Header.BodyRoot, head.BlockID, head.ExecutionHash)
		}
		history = append(history, step)
	}
	batches := []priceBatch{{Steps: history[:101]}, {Steps: history[101:]}}
	for i := range batches {
		group := &batches[i]
		var records [][]byte
		for _, s := range group.Steps {
			records = append(records, s.Signed)
		}
		published := f.replica.source.parentRoot
		m, blobs, err := da.BuildBatch(records, image.Schedule, published, f.n.SourceInput)
		if err != nil || m.ParentBlockID != f.replica.Head().BlockID {
			t.Fatal("batch parent", err)
		}
		group.Manifest = m
		group.Stream, err = da.Unpack(blobs, int(m.EncodedLength))
		if err != nil {
			t.Fatal(err)
		}
		rows, err := da.RecoverBatch(m, blobs, image.Schedule, published)
		if err != nil || len(rows) != len(records) {
			t.Fatal("batch decode", err)
		}
		for j := range rows {
			input := &rows[j]
			h := input.Header.Height
			if !sameReplayBytes(*input, records[j]) {
				t.Fatal("DA changed signed input", h)
			}
			if h == 1 {
				stage(f.replica, "1")
			}
			if h == 100 {
				stage(f.replica, "2")
			}
			if err := f.replica.ApplyAcceptedReplay(t.Context(), input); err != nil {
				t.Fatal(h, err)
			}
			var out bytes.Buffer
			if err := f.replica.History().WriteTransition(t.Context(), &out, input); err != nil {
				t.Fatal(h, err)
			}
			group.Steps[j].Transition = out.Bytes()
		}
		if f.replica.Head().BlockID != m.LastBlockID {
			t.Fatal("wrong batch endpoint")
		}
	}
	if f.n.Head() != f.replica.Head() {
		t.Fatal("replay heads differ")
	}
	checkStoredPriceReceipts(t, "signed", f.n)
	checkStoredPriceReceipts(t, "DA", f.replica)
	data, err := json.Marshal(batches)
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_PRICE_EXPORT", "da", "price-history.json.gz", data)
	checkPriceConflicts(t, f.replica)
	if err := f.n.Close(); err != nil {
		t.Fatal(err)
	}
	f.n = nil
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHistoricalDAPrice$", "-test.v")
	child.Env = append(os.Environ(), "METIS_PRICE_QUERY_DIR="+dir)
	output, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated fee reads: %v\n%s", err, output)
	}
	t.Log(string(output))
	// Leave a valid-length wrong price and a missing one for verified startup repair.
	f.n, err = OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []uint64{80, 81} {
		header := f.n.GetHeaderByNumber(e)
		price, err := storage.NewExecution(f.n.el, f.n.cl).BlockDAPrice(header.Hash())
		if err != nil || price != map[uint64]uint64{80: 35499, 81: 13941}[e] {
			t.Fatal("rebuild", e, price, err)
		}
	}
}

func checkStoredPriceReceipts(t *testing.T, installation string, n *Node) {
	t.Helper()
	// Each stored receipt is [success, cumulative gas, empty logs]. Encode
	// the known 335,015 and 670,030 gas totals independently of geth.
	for _, tc := range []struct {
		e    uint64
		want []byte
	}{
		{80, hexutil.MustDecode("0xcec60183051ca7c0c601830a394ec0")},
		{81, hexutil.MustDecode("0xc7c60183051ca7c0")},
	} {
		hash := rawdb.ReadCanonicalHash(n.el, tc.e)
		got := rawdb.ReadReceiptsRLP(n.el, hash, tc.e)
		if !bytes.Equal(got, tc.want) {
			t.Errorf("%s E%d stored receipt RLP %x, want %x", installation, tc.e, got, tc.want)
		}
	}
}

func checkWrongPrice(t *testing.T, f *requestHistory, r *protocol.Record) []byte {
	t.Helper()
	old, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	bad := *r
	bad.DAGasPrice++
	stale, err := bad.ReplayInputs()
	if err != nil || old.EqualInputs(&stale) {
		t.Fatal("price ignored", err)
	}
	wire, err := bad.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := da.BuildBatch([][]byte{wire}, f.n.image.Schedule, f.n.source.parentRoot, f.n.SourceInput); err == nil || !strings.Contains(err.Error(), "committed") {
		t.Fatal("accepted stale body root", err)
	}
	bad.Signature = nil
	if _, err := f.val.SignResult(t.Context(), &bad, 0); !errors.Is(err, storage.ErrConflictingSigningIntent) {
		t.Fatal("price-only signing retry", err)
	}
	bad.Header.BodyRoot, err = bad.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	bad.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &bad.Header)
	wire, err = bad.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	m, blobs, err := da.BuildBatch([][]byte{wire}, f.n.image.Schedule, f.n.source.parentRoot, f.n.SourceInput)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := da.RecoverBatch(m, blobs, f.n.image.Schedule, f.n.source.parentRoot)
	if err != nil || len(rows) != 1 || rows[0].DAGasPrice != bad.DAGasPrice {
		t.Fatal("changed commitments did not reconstruct", err)
	}
	if _, err := f.n.round().Verify(t.Context(), &bad); !errors.Is(err, consensus.ErrDAGasPrice) {
		t.Fatal("signed price check", err)
	}
	if _, err := f.n.round().ReplayConditional(t.Context(), &rows[0]); !errors.Is(err, consensus.ErrDAGasPrice) {
		t.Fatal("conditional price check", err)
	}
	return wire
}

// Metered reads fail immediately outside the public CL rows. The child opens
// only the two history databases, without a trie, state generation or replay.
type priceHistoryDB struct {
	*pebble.Database
	forbidden atomic.Int32
	failure   error
}

func (s *priceHistoryDB) check(key []byte) error {
	if bytes.HasPrefix(key, []byte("metis/da-price/")) {
		return s.failure
	}
	if !bytes.HasPrefix(key, []byte("replay/")) && !bytes.HasPrefix(key, []byte("commit/")) {
		s.forbidden.Add(1)
		return errors.New("forbidden historical read")
	}
	return nil
}
func (s *priceHistoryDB) Get(key []byte) ([]byte, error) {
	if err := s.check(key); err != nil {
		return nil, err
	}
	return s.Database.Get(key)
}
func (s *priceHistoryDB) Has(key []byte) (bool, error) {
	if err := s.check(key); err != nil {
		return false, err
	}
	return s.Database.Has(key)
}

func (s *priceHistoryDB) NewIterator(prefix, start []byte) ethdb.Iterator {
	if err := s.check(prefix); err != nil {
		panic(err)
	}
	return s.Database.NewIterator(prefix, start)
}

// OpenState requests the trie before it can open either current or old state.
type forbiddenPriceState struct {
	elstate.Database
	forbidden *atomic.Int32
}

func (s forbiddenPriceState) TrieDB() *triedb.Database {
	s.forbidden.Add(1)
	panic("forbidden execution state read")
}

func isolatedReceipts(t *testing.T, dir string, image *genesis.Image) {
	open := func(name string, readonly bool) *pebble.Database {
		db, err := pebble.New(filepath.Join(dir, "genesis", name), 16, 16, "", readonly)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
		return db
	}
	db := open("cl", false)
	el := rawdb.NewDatabase(open("el", true))
	raw, err := db.Get([]byte(storage.CommonHeadKey))
	var head protocol.Head
	if err != nil || protocol.UnmarshalSSZ(&head, raw) != nil || head.H != 103 || head.E != 81 {
		t.Fatal("not installed", err)
	}
	cl := &priceHistoryDB{Database: db}
	history := &History{head: head, installedBackend: &installedBackend{
		image: image, config: image.RuntimeChainConfig(), el: el, cl: cl,
		db: forbiddenPriceState{forbidden: &cl.forbidden},
	}}
	chain := history.ExecutionChain()
	server, err := metisrpc.NewServer(history.readView, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := gethrpc.DialInProc(server)
	defer client.Close()
	// Each creation used 335,015 gas at 22,947 wei in E80 or 20,133 in E81.
	// Pin the totals independently of the execution fields returned by either RPC.
	for _, tc := range []struct {
		e, h, price, fee, total uint64
		count                   int
	}{
		{80, 100, 35_499, 6_176_826, 7_693_766_031, 2},
		{81, 103, 13_941, 2_425_734, 6_747_282_729, 1},
	} {
		wantFee, wantTotal := new(big.Int).SetUint64(tc.fee), new(big.Int).SetUint64(tc.total)
		block := chain.GetBlock(rawdb.ReadCanonicalHash(el, tc.e), tc.e)
		if block == nil || len(block.Transactions()) != tc.count || *block.Header().SlotNumber != tc.h {
			t.Fatal("missing priced block", tc.e)
		}
		hash := block.Hash()
		key := archivedDAPriceKey(hash)
		original, err := db.Get(key)
		if err != nil || !bytes.Equal(original, binary.BigEndian.AppendUint64(nil, tc.price)) {
			t.Fatal("BE64 index", tc.e, err)
		}
		receipts := rawdb.ReadReceiptsRLP(el, hash, tc.e)
		if len(receipts) == 0 {
			t.Fatal("no stored RLP")
		}
		for _, value := range [][]byte{original, nil, {1}, make([]byte, 9)} {
			if value == nil {
				err = db.Delete(key)
			} else {
				err = db.Put(key, value)
			}
			if err != nil {
				t.Fatal(err)
			}
			var all []*metisrpc.FeeReceipt
			if err := client.CallContext(t.Context(), &all, "eth_getBlockReceipts", hash); err != nil || len(all) != tc.count {
				t.Fatal(tc.e, err)
			}
			for i, tx := range block.Transactions() {
				var single *metisrpc.FeeReceipt
				if err := client.CallContext(t.Context(), &single, "eth_getTransactionReceipt", tx.Hash()); err != nil {
					t.Fatal(err)
				}
				for _, r := range []*metisrpc.FeeReceipt{single, all[i]} {
					if r == nil || r.BlockHash != hash || r.TransactionHash != tx.Hash() || len(tx.Data()) != 46 || r.DAGasUsed != 174 || uint64(r.DAGasPrice) != tc.price ||
						r.DAFee == nil || r.DAFee.ToInt().Cmp(wantFee) != 0 || r.EffectiveGasPrice == nil || r.TotalNetworkFee == nil {
						t.Fatalf("E%d #%d: %+v", tc.e, i, r)
					}
					if r.TotalNetworkFee.ToInt().Cmp(wantTotal) != 0 {
						t.Fatalf("E%d #%d (index length %d): total network fee %s, want %s", tc.e, i, len(value), r.TotalNetworkFee.ToInt(), wantTotal)
					}
					total := new(big.Int).Mul(new(big.Int).SetUint64(uint64(r.GasUsed)), r.EffectiveGasPrice.ToInt())
					if total.Add(total, wantFee).Cmp(r.TotalNetworkFee.ToInt()) != 0 {
						t.Fatal("total fee", tx.Hash())
					}
				}
				if len(value) == 8 {
					b, err := tx.MarshalBinary()
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("E%d raw=%x price=%d fee=%d total=%s", tc.e, b, tc.price, tc.fee, single.TotalNetworkFee.ToInt())
				}
			}
			derived, _, err := chain.BlockReceipts(block.Header())
			if err != nil || types.DeriveSha(derived, trie.NewStackTrie(nil)) != block.ReceiptHash() || !bytes.Equal(receipts, rawdb.ReadReceiptsRLP(el, hash, tc.e)) {
				t.Fatal("receipt RLP or root changed", err)
			}
		}
		cl.failure = errors.New("index I/O failure")
		if _, err := chain.TransactionReceipt(t.Context(), block.Transactions()[0].Hash()); !errors.Is(err, cl.failure) {
			t.Fatal("masked transaction I/O", err)
		}
		if _, err := chain.BlockFeeReceipts(t.Context(), block.Header()); !errors.Is(err, cl.failure) {
			t.Fatal("masked block I/O", err)
		}
		cl.failure = nil
		if tc.e == 80 {
			err = db.Put(key, make([]byte, 8))
		} else {
			err = db.Delete(key)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("forbidden reads=%d", cl.forbidden.Load())
	if cl.forbidden.Load() != 0 {
		t.Fatal("fee query touched private history")
	}
}

func checkPriceConflicts(t *testing.T, n *Node) {
	h := n.GetHeaderByNumber(80)
	records := n.Records()
	r, err := records.InstalledReplay(100)
	if err != nil {
		t.Fatal(err)
	}
	key := storage.ReplayKey(100)
	original, err := n.cl.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = n.cl.Delete(archivedDAPriceKey(h.Hash())); err != nil {
		t.Fatal(err)
	}
	chain := n.ExecutionChain()
	block, err := chain.BlockFeeReceipts(t.Context(), h)
	if err != nil || len(block) != 2 || block[0].DAGasPrice != 35499 {
		t.Fatal("unmodified E80 recovery", err)
	}
	tx := block[0].Receipt.TxHash
	if receipt, err := chain.TransactionReceipt(t.Context(), tx); err != nil || receipt == nil || receipt.DAGasPrice != 35499 {
		t.Fatal("unmodified E80 transaction", err)
	}
	const (
		headerMismatch = "installed NORMAL differs from execution header"
		bodyMismatch   = "installed NORMAL body root mismatch"
		commitMismatch = "installed NORMAL BlockID mismatch"
	)
	checkRejected := func(name, want string) {
		t.Helper()
		if receipts, err := chain.BlockFeeReceipts(t.Context(), h); receipts != nil || err == nil || err.Error() != want {
			t.Fatalf("%s block recovery: got %v, want %s", name, err, want)
		}
		if receipt, err := chain.TransactionReceipt(t.Context(), tx); receipt != nil || err == nil || err.Error() != want {
			t.Fatalf("%s transaction recovery: got %v, want %s", name, err, want)
		}
	}
	for _, tc := range []struct {
		name, want string
		edit       func(*protocol.ReplayRecord)
	}{
		{"height", headerMismatch, func(r *protocol.ReplayRecord) { r.Header.Height++ }},
		{"network", headerMismatch, func(r *protocol.ReplayRecord) { r.Header.NetworkInstanceID[0] ^= 1 }},
		{"kind", headerMismatch, func(r *protocol.ReplayRecord) { r.Header.Kind = byte(protocol.NoReveal) }},
		{"execution", headerMismatch, func(r *protocol.ReplayRecord) { r.Header.ExecutionHash[0] ^= 1 }},
		{"body", bodyMismatch, func(r *protocol.ReplayRecord) { r.DAGasPrice++ }},
		{"recommitted price", commitMismatch, func(r *protocol.ReplayRecord) {
			r.DAGasPrice++
			r.Header.BodyRoot, err = r.BodyRoot()
			if err != nil {
				t.Fatal(err)
			}
		}},
	} {
		changed := r
		tc.edit(&changed)
		raw, err := changed.MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		if err = n.cl.Put(key, raw); err != nil {
			t.Fatal(err)
		}
		checkRejected(tc.name, tc.want)
	}
	if err := n.cl.Put(key, original); err != nil {
		t.Fatal(err)
	}
	wrong := types.CopyHeader(h)
	*wrong.SlotNumber = 101
	if _, err := records.NormalDAPrice(wrong); err == nil || err.Error() != headerMismatch {
		t.Fatal("wrong slot", err)
	}
	if err := n.cl.Put(storage.CommitKey(100), make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	checkRejected("independent commit", commitMismatch)
}

// H1 publishes a new L1 anchor. H2 inherits E1 but has a different price.
// Only H1 has been archived when the installation stops.
func TestInterruptedRangeDAPrice(t *testing.T) {
	t.Parallel()
	src := replayedSource(t, 2)
	verifier, proof, load := installedTestRange(t, src, 1, 2)
	fees := captureFeeHistory(t, src, src.GetHeaderByNumber(1))
	want, err := metisrpc.ReadReceipt(t.Context(), src.ExecutionChain(), fees.receipts[0].tx)
	if err != nil || want == nil || want.DAGasPrice != 875_001 || want.DAFee == nil || want.DAFee.ToInt().Cmp(big.NewInt(152_250_174)) != 0 {
		t.Fatal("unexpected H1 receipt", want, err)
	}
	key := archivedDAPriceKey(fees.hash)
	for _, tc := range []struct {
		name           string
		value          []byte
		interruptAgain bool
	}{
		{"missing", nil, false},
		{"short", []byte{1}, false},
		{"long", make([]byte, 9), false},
		{"wrong price", binary.BigEndian.AppendUint64(nil, 35_499), false},
		{"interrupted repair", binary.BigEndian.AppendUint64(nil, 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			n := installed(t, dir, src.image)
			defer func() {
				if n != nil {
					_ = n.Close()
				}
			}()
			interruptAfterRangeStep(t, n, func() error {
				return n.InstallSignatureRange(t.Context(), verifier, &proof, load)
			})
			fees.assertIndexes(t, n.cl)
			if tc.value == nil {
				if err := n.cl.Delete(key); err != nil {
					t.Fatal(err)
				}
			} else if err := n.cl.Put(key, tc.value); err != nil {
				t.Fatal(err)
			}
			if tc.interruptAgain {
				// H2 is now durable, but H1's repair must wait for CommonHead.
				interruptAfterRangeStep(t, n, func() error { return n.restoreEvidenceRange(t.Context()) })
				if got, err := n.cl.Get(key); err != nil || !bytes.Equal(got, tc.value) {
					t.Fatalf("price changed before range publication: %x, %v", got, err)
				}
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n, err := OpenNode(dir, src.image)
			if err != nil || n.Head() != src.Head() {
				t.Fatal("range recovery", err)
			}
			server, err := metisrpc.NewServer(n.InstalledView, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Stop()
			client := gethrpc.DialInProc(server)
			defer client.Close()
			assertSingleTxReceipts(t, client, want, "first restart")
			// Missing and malformed rows would also pass the RPC checks by fallback.
			fees.assertBlock(t, n)
		})
	}
}

// A zero ceiling makes the actual fee zero even with positive L1 input fees.
func TestZeroDAPriceReceipts(t *testing.T) {
	dir := archivedSourceDirectory(t)
	path := filepath.Join(dir, "manifest.json")
	manifest, err := genesis.ReadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	manifest.DA.Minimum, manifest.DA.Maximum = 0, 0
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	image, err := genesis.Generate(dir, "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	f := newRequestNodes(t, image)
	f.normal(originReader(t, f.n, f.other, 0))
	head := f.n.Head()
	input, err := f.n.Records().InstalledReplay(head.H)
	if err != nil || input.DAGasPrice != 0 {
		t.Fatal("zero price NORMAL", err)
	}
	key := archivedDAPriceKey(head.ExecutionHash)
	if b, err := f.n.cl.Get(key); err != nil || !bytes.Equal(b, make([]byte, 8)) {
		t.Fatalf("zero index %x: %v", b, err)
	}
	server, err := metisrpc.NewServer(f.n.InstalledView, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	client := gethrpc.DialInProc(server)
	defer client.Close()
	hash := f.n.ExecutionChain().GetBlock(head.ExecutionHash, head.E).Transactions()[0].Hash()
	// A numeric zero value would also pass if the RPC omitted daGasPrice.
	type receipt struct {
		DAGasUsed         hexutil.Uint64 `json:"daGasUsed"`
		DAGasPrice        string         `json:"daGasPrice"`
		DAFee             string         `json:"daFee"`
		GasUsed           hexutil.Uint64 `json:"gasUsed"`
		EffectiveGasPrice *hexutil.Big   `json:"effectiveGasPrice"`
		TotalNetworkFee   *hexutil.Big   `json:"totalNetworkFee"`
	}
	check := func() {
		t.Helper()
		var single *receipt
		var block []*receipt
		if err := client.CallContext(t.Context(), &single, "eth_getTransactionReceipt", hash); err != nil {
			t.Fatal(err)
		}
		if err := client.CallContext(t.Context(), &block, "eth_getBlockReceipts", head.ExecutionHash); err != nil || len(block) != 1 {
			t.Fatal("zero price block", err)
		}
		for _, r := range []*receipt{single, block[0]} {
			if r == nil || r.DAGasUsed != 174 || r.DAGasPrice != "0x0" || r.DAFee != "0x0" ||
				r.EffectiveGasPrice == nil || r.TotalNetworkFee == nil ||
				r.TotalNetworkFee.ToInt().Cmp(new(big.Int).Mul(r.EffectiveGasPrice.ToInt(), new(big.Int).SetUint64(uint64(r.GasUsed)))) != 0 {
				t.Fatalf("zero price fees: %+v", r)
			}
		}
	}
	// Each source must work alone. A zero row must never trigger fallback.
	if err := f.n.cl.Delete(key); err != nil {
		t.Fatal(err)
	}
	check()
	if err := f.n.cl.Put(key, make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	if err := f.n.cl.Delete(storage.ReplayKey(head.H)); err != nil {
		t.Fatal(err)
	}
	check()
}
