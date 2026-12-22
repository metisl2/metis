package node

import (
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/pathdb"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	chainsnapshot "github.com/metisl2/metis/snapshot"
)

// The next EVM block at E301 can request E45, exactly 256 blocks back.
func TestSnapshotBlockHashWindow(t *testing.T) {
	var headers []*types.Header
	for e := int64(0); e <= 300; e++ {
		h := &types.Header{Number: big.NewInt(e), Difficulty: new(big.Int), Root: types.EmptyRootHash, TxHash: types.EmptyTxsHash, UncleHash: types.EmptyUncleHash}
		if e > 0 {
			h.ParentHash = headers[e-1].Hash()
		}
		headers = append(headers, h)
	}
	tip := headers[300]
	base := protocol.Head{E: 300, ExecutionHash: tip.Hash(), ExecutionRoot: tip.Root}
	el := rawdb.NewMemoryDatabase()
	stateDB := rawdb.NewMemoryDatabase()
	td := triedb.NewDatabase(stateDB, &triedb.Config{PathDB: pathdb.Defaults})
	t.Cleanup(func() {
		_ = td.Close()
		_ = stateDB.Close()
		_ = el.Close()
	})
	n := &Node{installedBackend: &installedBackend{
		el: el, stateDB: stateDB, trie: td, image: &genesis.Image{Execution: &core.Genesis{}},
	}}
	body, err := rlp.EncodeToBytes(&types.Body{})
	if err != nil {
		t.Fatal(err)
	}
	s := chainsnapshot.Snapshot{Body: body, Headers: slices.Clone(headers[45:])}
	slices.Reverse(s.Headers)
	if err := n.installExecutionSnapshot(base.Anchor(protocol.OutboxCheckpoint{}), &s); err != nil {
		t.Fatal(err)
	}
	n.head = base
	next := &types.Header{Number: big.NewInt(301), ParentHash: tip.Hash()}
	lookup := core.GetHashFn(next, n)
	if lookup(45) != headers[45].Hash() || lookup(300) != tip.Hash() || n.GetHeaderByNumber(44) != nil {
		t.Fatal("installed BLOCKHASH history differs from the E301 window")
	}
	// An explicitly empty withdrawals list differs from the tip's absent list.
	s.Body, err = rlp.EncodeToBytes(&types.Body{Withdrawals: types.Withdrawals{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.installExecutionSnapshot(base.Anchor(protocol.OutboxCheckpoint{}), &s); err == nil || !strings.Contains(err.Error(), "body mismatch") {
		t.Fatalf("accepted body inconsistent with header: %v", err)
	}
	s.Body = body
	s.Headers = s.Headers[:len(s.Headers)-1]
	if err := n.installExecutionSnapshot(base.Anchor(protocol.OutboxCheckpoint{}), &s); err == nil || !strings.Contains(err.Error(), "window length") {
		t.Fatalf("accepted truncated history: %v", err)
	}
}
