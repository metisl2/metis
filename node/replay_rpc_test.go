package node

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb/database"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testgenesis"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/storage"
)

// replayedSource is a node that installed the first heights of the source
// history archive. Its height 1 is a NORMAL.
func replayedSource(t *testing.T, last uint64) *Node {
	t.Helper()
	dir := archivedSourceDirectory(t)
	n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	t.Cleanup(func() { _ = n.Close() })
	if err := n.ReplayDirectory(t.Context(), dir, last, nil); err != nil {
		t.Fatal(err)
	}
	return n
}

// The replay record, input and Witness of an installed height are installed
// rows: they are served while no state generation can be opened. The parent
// openings need the state of the height.
func TestReplayRowsWithoutStateGeneration(t *testing.T) {
	t.Parallel()
	n := replayedSource(t, 1)
	busy := errors.New("no state generation")
	open := func(context.Context) (metisrpc.InstalledView, func(), error) { return nil, nil, busy }
	server := gethrpc.NewServer()
	t.Cleanup(server.Stop)

	for _, api := range metisrpc.APIs(n.InstalledView, open, nil, nil, nil) {
		if err := server.RegisterName(api.Namespace, api.Service); err != nil {
			t.Fatal(err)
		}
	}
	client := gethrpc.DialInProc(server)
	t.Cleanup(client.Close)

	var record hexutil.Bytes
	if err := client.CallContext(t.Context(), &record, "metis_getReplayRecord", hexutil.Uint64(1)); err != nil || len(record) == 0 {
		t.Fatalf("replay record: %v", err)
	}
	var in metisrpc.ReplayInput
	if err := client.CallContext(t.Context(), &in, "metis_getReplayInput", hexutil.Uint64(1)); err != nil || in.Header == nil {
		t.Fatalf("replay input: %v", err)
	}
	var part hexutil.Bytes
	if err := client.CallContext(t.Context(), &part, "metis_getReplayWitness", hexutil.Uint64(1), hexutil.Uint64(0)); err != nil || len(part) == 0 {
		t.Fatalf("replay witness: %v", err)
	}
	err := client.CallContext(t.Context(), new(metisrpc.ReplayParent), "metis_getReplayParent", hexutil.Uint64(1))
	if err == nil || !strings.Contains(err.Error(), busy.Error()) {
		t.Fatalf("replay parent opened no state: %v", err)
	}
}

// A height whose installed execution header is gone is missing history, which
// a client tells from other failures by its error code.
func TestReplayMissingHeaderCode(t *testing.T) {
	t.Parallel()
	n := replayedSource(t, 1)
	server, err := metisrpc.NewServer(n.InstalledView, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := gethrpc.DialInProc(server)
	t.Cleanup(client.Close)
	calls := map[string]any{
		"metis_getReplayInput":  new(metisrpc.ReplayInput),
		"metis_getReplayParent": new(metisrpc.ReplayParent),
	}

	for method, out := range calls {
		if err := client.CallContext(t.Context(), out, method, hexutil.Uint64(1)); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
	}
	head := n.Head()
	rawdb.DeleteHeader(n.el, head.ExecutionHash, head.E)

	for method, out := range calls {
		err := client.CallContext(t.Context(), out, method, hexutil.Uint64(1))
		coded, ok := errors.AsType[gethrpc.Error](err)
		if !ok || coded.ErrorCode() != storage.HistoryUnavailableCode {
			t.Fatalf("%s without its header: %v", method, err)
		}
	}
}

// The state of the height is opened under the context of the request, so a
// request cancelled while it waits for that state stops waiting.
func TestReplayParentCancellation(t *testing.T) {
	t.Parallel()
	n := replayedSource(t, 1)
	ctx, cancel := context.WithCancelCause(t.Context())
	stopped := errors.New("request cancelled")
	var seen error
	view := n.InstalledView()
	view.Chain = execution.NewChain(n.History(), storage.NewExecution(n.el, n.cl), func(inner context.Context, _ common.Hash) (*elstate.StateDB, error) {
		cancel(stopped)
		if seen = context.Cause(inner); seen == nil {
			return nil, errors.New("the lookup did not see the cancellation")
		}
		return nil, seen
	}, n.image.Execution.Number, n.image.Schedule)

	if _, err := view.ReplayParent(ctx, 1); !errors.Is(err, stopped) || !errors.Is(seen, stopped) {
		t.Fatalf("cancellation did not reach the state lookup: %v, %v", err, seen)
	}
}

// A row the replay of a height needs and the node no longer has is missing
// history. The call fails with that code and does not answer without the row,
// which a client could not tell from a height that needs none.
func TestReplayMissingRowCode(t *testing.T) {
	t.Parallel()
	n := replayedSource(t, 5)
	server, err := metisrpc.NewServer(n.InstalledView, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := gethrpc.DialInProc(server)
	t.Cleanup(client.Close)
	input := func(height uint64) (*metisrpc.ReplayInput, error) {
		in := new(metisrpc.ReplayInput)
		return in, client.CallContext(t.Context(), in, "metis_getReplayInput", hexutil.Uint64(height))
	}

	// A null field is decoded as the four bytes of the word.
	present := func(raw json.RawMessage) bool { return len(raw) != 0 && string(raw) != "null" }

	// The archive has an UPDATE a NORMAL publishes at once, one that stays
	// pending, and a candidate that was executed.
	first, _ := input(1)
	pending, _ := input(2)
	rejected, _ := input(5)
	if first == nil || !present(first.History) || present(first.PendingHistory) {
		t.Fatal("height 1 is not an UPDATE its NORMAL publishes")
	}
	if pending == nil || !present(pending.PendingHistory) {
		t.Fatal("height 2 leaves no source pending")
	}
	if rejected == nil || rejected.CandidateHeader == nil {
		t.Fatal("height 5 rejects no executed candidate")
	}

	// An archived History is a reference to another row; removing the row
	// it names leaves the reference in place.
	historyRow := func(height uint64) []byte {
		t.Helper()
		ref, err := n.cl.Get(storage.ArchiveSourceKey(height))
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}

	for _, c := range []struct {
		name   string
		height uint64
		key    []byte
	}{
		{"UPDATE history", 1, storage.ArchiveSourceKey(1)},
		{"pending source history", 2, storage.ArchiveSourceKey(2)},
		{"archived source", 1, historyRow(1)},
		{"archived source", 2, historyRow(2)},
		{"parent publication", 5, storage.CommitKey(4)},
		{"candidate opening", 5, storage.CandidateKey(5)},
		{"replay record", 1, storage.ReplayKey(1)},
		{"header commit", 1, storage.CommitKey(1)},
		{"execution requests", 1, append([]byte("metis/requests/"), first.Head.ExecutionHash[:]...)},
		{"source input", 1, storage.SourceInputKey(first.Published.AnchorRoot)},
	} {
		row, err := n.cl.Get(c.key)
		if err != nil {
			t.Fatalf("%s row: %v", c.name, err)
		}
		if err := n.cl.Delete(c.key); err != nil {
			t.Fatal(err)
		}
		_, err = input(c.height)
		if err := n.cl.Put(c.key, row); err != nil {
			t.Fatal(err)
		}
		coded, ok := errors.AsType[gethrpc.Error](err)
		if !ok || coded.ErrorCode() != storage.HistoryUnavailableCode || !strings.Contains(err.Error(), c.name) {
			t.Fatalf("height %d without its %s: %v", c.height, c.name, err)
		}
	}

	// An installed block whose canonical hash mapping is gone is missing
	// history, while a mapping naming another block stays outside published
	// history.
	head, err := n.InstalledView().InstalledHeadAt(1)
	if err != nil {
		t.Fatal(err)
	}
	rawdb.DeleteCanonicalHash(n.el, head.E)
	_, err = input(1)
	rawdb.WriteCanonicalHash(n.el, head.ExecutionHash, head.E)
	coded, ok := errors.AsType[gethrpc.Error](err)
	if !ok || coded.ErrorCode() != storage.HistoryUnavailableCode || !strings.Contains(err.Error(), "execution canonical hash") {
		t.Fatalf("height 1 without its canonical hash: %v", err)
	}

	// A retired signature does not hide the unsigned replay.
	sidecar, err := n.cl.Get(storage.SignatureSidecarKey(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.cl.Delete(storage.SignatureSidecarKey(1)); err != nil {
		t.Fatal(err)
	}
	unsigned, err := input(1)
	if err := n.cl.Put(storage.SignatureSidecarKey(1), sidecar); err != nil {
		t.Fatal(err)
	}
	if err != nil || unsigned == nil || unsigned.Record != nil && len(*unsigned.Record) != 0 {
		t.Fatalf("unsigned replay without its signature sidecar: %v, %v", unsigned, err)
	}
}

// A row that opening a replay parent needs is missing history as well: the
// call fails with that code rather than a generic error.
func TestReplayParentMissingRowCode(t *testing.T) {
	t.Parallel()
	n := replayedSource(t, 5)
	server, err := metisrpc.NewServer(n.InstalledView, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := gethrpc.DialInProc(server)
	t.Cleanup(client.Close)
	parent := func(height uint64) error {
		out := new(metisrpc.ReplayParent)
		return client.CallContext(t.Context(), out, "metis_getReplayParent", hexutil.Uint64(height))
	}

	if err := parent(1); err != nil {
		t.Fatal(err)
	}
	if err := parent(5); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name   string
		height uint64
		key    []byte
	}{
		{"header commit", 1, storage.CommitKey(1)},
		{"replay record", 1, storage.ReplayKey(1)},
		{"replay record", 5, storage.ReplayKey(5)},
	} {
		row, err := n.cl.Get(c.key)
		if err != nil {
			t.Fatalf("%s row: %v", c.name, err)
		}
		if err := n.cl.Delete(c.key); err != nil {
			t.Fatal(err)
		}
		err = parent(c.height)
		if err := n.cl.Put(c.key, row); err != nil {
			t.Fatal(err)
		}
		coded, ok := errors.AsType[gethrpc.Error](err)
		if !ok || coded.ErrorCode() != storage.HistoryUnavailableCode || !strings.Contains(err.Error(), c.name) {
			t.Fatalf("parent at height %d without its %s: %v", c.height, c.name, err)
		}
	}

	// The native state kept for the parent is a required row too.
	head, err := n.InstalledView().InstalledHeadAt(1)
	if err != nil {
		t.Fatal(err)
	}
	key := storage.NativeSnapshotKey(head.ConsensusRoot)
	row, err := n.stateDB.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.stateDB.Delete(key); err != nil {
		t.Fatal(err)
	}
	err = parent(1)
	if putErr := n.stateDB.Put(key, row); putErr != nil {
		t.Fatal(putErr)
	}
	coded, ok := errors.AsType[gethrpc.Error](err)
	if !ok || coded.ErrorCode() != storage.HistoryUnavailableCode || !strings.Contains(err.Error(), "native state") {
		t.Fatalf("parent at height 1 without its native state: %v", err)
	}
}

// The replay input of a height with a large record passes the 32 MiB a geth
// WebSocket client reads by default: it carries the signed record and the
// replay record. HTTP returns it, and so does a WebSocket client that raises
// its limit.
func checkLargeReplayInput(t *testing.T, n *Node, height uint64) {
	t.Helper()

	const defaultLimit = 32 << 20
	server, err := metisrpc.NewServer(n.InstalledView, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	plain := httptest.NewServer(server)
	t.Cleanup(plain.Close)
	socket := httptest.NewServer(server.WebsocketHandler([]string{"*"}))
	t.Cleanup(socket.Close)
	socketURL := "ws" + strings.TrimPrefix(socket.URL, "http")

	call := func(url string, options ...gethrpc.ClientOption) (int, error) {
		client, err := gethrpc.DialOptions(t.Context(), url, options...)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		var result json.RawMessage
		err = client.CallContext(t.Context(), &result, "metis_getReplayInput", hexutil.Uint64(height))
		return len(result), err
	}

	size, err := call(plain.URL)
	if err != nil || size <= defaultLimit {
		t.Fatalf("replay input of %d bytes over HTTP: %v", size, err)
	}
	if _, err := call(socketURL); err == nil {
		t.Fatal("the default WebSocket client read a result over its limit")
	}
	if raised, err := call(socketURL, gethrpc.WithWebsocketMessageSizeLimit(2*defaultLimit)); err != nil || raised != size {
		t.Fatalf("replay input of %d bytes over a raised WebSocket limit: %v", raised, err)
	}
}

// An installed NORMAL whose hash-to-number mapping is gone is missing
// history, both as the installed head and as a past height.
func TestReplayInputMissingReverseIndex(t *testing.T) {
	t.Parallel()
	for _, last := range []uint64{1, 5} {
		n := replayedSource(t, last)
		server, err := metisrpc.NewServer(n.InstalledView, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(server.Stop)
		client := gethrpc.DialInProc(server)
		t.Cleanup(client.Close)
		input := func() (in metisrpc.ReplayInput, err error) {
			return in, client.CallContext(t.Context(), &in, "metis_getReplayInput", hexutil.Uint64(1))
		}

		in, err := input()
		if err != nil || in.Header == nil {
			t.Fatalf("height 1 of %d is no NORMAL: %v", last, err)
		}
		head, err := n.InstalledView().InstalledHeadAt(1)
		if err != nil {
			t.Fatal(err)
		}

		rawdb.DeleteHeaderNumber(n.el, head.ExecutionHash)
		_, err = input()
		coded, ok := errors.AsType[gethrpc.Error](err)
		if !ok || coded.ErrorCode() != storage.HistoryUnavailableCode {
			t.Fatalf("height 1 of %d without its block number: %v", last, err)
		}

		rawdb.WriteHeaderNumber(n.el, head.ExecutionHash, head.E)
		if _, err := input(); err != nil {
			t.Fatalf("height 1 of %d with its block number restored: %v", last, err)
		}
	}
}

// An installed execution header whose row is gone is unavailable history of
// the replay input and of the replay parent. A stored header that is not the
// block's is a fault of the store, which a client must not take for pruning.
func TestReplayExecutionHeaderFaults(t *testing.T) {
	t.Parallel()
	for _, last := range []uint64{1, 5} {
		n := replayedSource(t, last)
		server, err := metisrpc.NewServer(n.InstalledView, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(server.Stop)
		client := gethrpc.DialInProc(server)
		t.Cleanup(client.Close)
		calls := map[string]func() error{
			"metis_getReplayInput": func() error {
				var in metisrpc.ReplayInput
				return client.CallContext(t.Context(), &in, "metis_getReplayInput", hexutil.Uint64(1))
			},
			"metis_getReplayParent": func() error {
				var in metisrpc.ReplayParent
				return client.CallContext(t.Context(), &in, "metis_getReplayParent", hexutil.Uint64(1))
			},
		}
		code := func(err error) int {
			coded, ok := errors.AsType[gethrpc.Error](err)
			if !ok {
				t.Fatalf("no coded error: %v", err)
			}

			return coded.ErrorCode()
		}
		head, err := n.InstalledView().InstalledHeadAt(1)
		if err != nil {
			t.Fatal(err)
		}
		header := rawdb.ReadHeader(n.el, head.ExecutionHash, head.E)
		if header == nil {
			t.Fatal("no execution header of height 1")
		}

		rawdb.DeleteHeader(n.el, head.ExecutionHash, head.E)
		rawdb.WriteHeaderNumber(n.el, head.ExecutionHash, head.E)
		for name, call := range calls {
			if err := call(); code(err) != storage.HistoryUnavailableCode {
				t.Fatalf("%s of height 1 of %d without its header: %v", name, last, err)
			}
		}

		// The head of a past height is read back through its header before
		// these calls read it, and that read reports any header it cannot use
		// as unavailable. Only the installed head reaches them unread.
		if last == 1 {
			other := types.CopyHeader(header)
			other.Extra = append(other.Extra, 1)
			raw, err := rlp.EncodeToBytes(other)
			if err != nil {
				t.Fatal(err)
			}
			key := append(binary.BigEndian.AppendUint64([]byte("h"), head.E), head.ExecutionHash.Bytes()...)
			if err := n.el.Put(key, raw); err != nil {
				t.Fatal(err)
			}
			for name, call := range calls {
				if err := call(); code(err) == storage.HistoryUnavailableCode {
					t.Fatalf("%s with another header stored: %v", name, err)
				}
			}
		}

		rawdb.WriteHeader(n.el, header)
		for name, call := range calls {
			if err := call(); err != nil {
				t.Fatalf("%s of height 1 of %d with its header restored: %v", name, last, err)
			}
		}
	}
}

// originFault is a state database whose tries are whole except the storage
// trie of L1Origin, which reads its nodes from originNodes.
type originFault struct {
	elstate.Database
	read error
}

func (d originFault) OpenStorageTrie(root common.Hash, addr common.Address, slots common.Hash, account elstate.Trie) (elstate.Trie, error) {
	if addr != genesis.OriginAddress() {
		return d.Database.OpenStorageTrie(root, addr, slots, account)
	}

	return trie.NewStateTrie(trie.StorageTrieID(root, crypto.Keccak256Hash(addr[:]), slots), originNodes{d.read})
}

// originNodes is a trie node store that answers every read with no node and
// one error.
type originNodes struct{ read error }

func (s originNodes) NodeReader(common.Hash) (database.NodeReader, error) { return s, nil }

func (s originNodes) Node(common.Hash, []byte, common.Hash) ([]byte, error) { return nil, s.read }

// geth reports an absent trie node and a failed read of one with the same
// error type. Through ReplayParent and its RPC, only the absent node of the
// L1Origin storage is missing history: a failed read keeps its cause and is no
// -32001, so that a client does not take a storage fault for pruning.
func TestReplayParentOriginStorageFault(t *testing.T) {
	t.Parallel()
	n := replayedSource(t, 1)
	h := n.History()
	var fault atomic.Pointer[originFault]
	view := func() *chainview.View {
		v := n.InstalledView()
		if f := fault.Load(); f != nil {
			open := func(_ context.Context, root common.Hash) (*elstate.StateDB, error) { return elstate.New(root, *f) }
			v.Chain = execution.NewChain(h, storage.NewExecution(h.el, h.cl), open, h.image.Execution.Number, h.image.Schedule)
		}

		return v
	}
	server, err := metisrpc.NewServer(view, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := gethrpc.DialInProc(server)
	t.Cleanup(client.Close)
	call := func() error {
		return client.CallContext(t.Context(), new(metisrpc.ReplayParent), "metis_getReplayParent", hexutil.Uint64(1))
	}

	if _, err := view().ReplayParent(t.Context(), 1); err != nil {
		t.Fatalf("intact state: %v", err)
	}
	if err := call(); err != nil {
		t.Fatalf("intact state over RPC: %v", err)
	}

	// The whole state database behind the wrapper still serves the parent.
	fault.Store(&originFault{Database: h.db})
	_, err = view().ReplayParent(t.Context(), 1)
	if missing, ok := errors.AsType[*execution.MissingHistory](err); !ok || missing.Kind != "execution state" || missing.Height != 1 {
		t.Fatalf("absent node: %v", err)
	}
	err = call()
	if coded, ok := errors.AsType[gethrpc.Error](err); !ok || coded.ErrorCode() != storage.HistoryUnavailableCode {
		t.Fatalf("absent node over RPC: %v", err)
	}

	fault.Store(&originFault{Database: h.db, read: io.ErrUnexpectedEOF})
	_, err = view().ReplayParent(t.Context(), 1)
	if _, ok := errors.AsType[*execution.MissingHistory](err); ok || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("failed read: %v", err)
	}
	err = call()
	coded, ok := errors.AsType[gethrpc.Error](err)
	if err == nil || (ok && coded.ErrorCode() == storage.HistoryUnavailableCode) || !strings.Contains(err.Error(), io.ErrUnexpectedEOF.Error()) {
		t.Fatalf("failed read over RPC: %v", err)
	}
}

// A real path database reports a node whose row is gone as a node of another
// hash, which is an error with a cause, as a failed read is. Through
// ReplayParent and its RPC the root of the L1Origin storage trie whose row is
// gone is missing history, and a row that holds other bytes is a fault.
//
// The state is read from the path database of a second node of the same
// history, closed so that its nodes are rows, and opened again for each case
// so that no cache answers for a row.
func TestReplayParentOriginStorageRootRow(t *testing.T) {
	t.Parallel()
	n := replayedSource(t, 1)
	h := n.History()
	other := replayedSource(t, 1)
	stateDir := other.stateDir
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	owner := crypto.Keccak256Hash(genesis.OriginAddress().Bytes())

	var state atomic.Pointer[elstate.Database]
	view := func() *chainview.View {
		v := n.InstalledView()
		open := func(ctx context.Context, root common.Hash) (*elstate.StateDB, error) {
			return execution.OpenState(ctx, root, *state.Load(), h.code)
		}
		v.Chain = execution.NewChain(h, storage.NewExecution(h.el, h.cl), open, h.image.Execution.Number, h.image.Schedule)

		return v
	}
	server, err := metisrpc.NewServer(view, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := gethrpc.DialInProc(server)
	t.Cleanup(client.Close)

	// parent serves the parent of height 1 from the stored state after edit.
	parent := func(edit func(db ethdb.Database)) (direct, called error) {
		db, nodes, err := storage.OpenPathState(stateDir, false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := storage.ClosePathState(db, nodes); err != nil {
				t.Fatal(err)
			}
		}()
		if edit != nil {
			edit(db)
		}
		opened := elstate.NewDatabase(nodes, h.code)
		state.Store(&opened)
		_, direct = view().ReplayParent(t.Context(), 1)
		called = client.CallContext(t.Context(), new(metisrpc.ReplayParent), "metis_getReplayParent", hexutil.Uint64(1))

		return direct, called
	}
	code := func(err error) int {
		if coded, ok := errors.AsType[gethrpc.Error](err); ok {
			return coded.ErrorCode()
		}

		return 0
	}

	if direct, called := parent(nil); direct != nil || called != nil {
		t.Fatalf("intact state: %v, %v", direct, called)
	}

	var root []byte
	direct, called := parent(func(db ethdb.Database) {
		if root = rawdb.ReadStorageTrieNode(db, owner, nil); len(root) == 0 {
			t.Fatal("the L1Origin storage root is no row of the path database")
		}
		rawdb.DeleteStorageTrieNode(db, owner, nil)
	})
	if missing, ok := errors.AsType[*execution.MissingHistory](direct); !ok || missing.Kind != "execution state" || missing.Height != 1 {
		t.Fatalf("no row: %v", direct)
	}
	if code(called) != storage.HistoryUnavailableCode {
		t.Fatalf("no row over RPC: %v", called)
	}

	direct, called = parent(func(db ethdb.Database) {
		rawdb.WriteStorageTrieNode(db, owner, nil, append([]byte{1}, root...))
	})
	if _, ok := errors.AsType[*execution.MissingHistory](direct); ok || direct == nil {
		t.Fatalf("a row of other bytes: %v", direct)
	}
	if called == nil || code(called) == storage.HistoryUnavailableCode {
		t.Fatalf("a row of other bytes over RPC: %v", called)
	}

	direct, called = parent(func(db ethdb.Database) { rawdb.WriteStorageTrieNode(db, owner, nil, root) })
	if direct != nil || called != nil {
		t.Fatalf("the row again: %v, %v", direct, called)
	}
}
