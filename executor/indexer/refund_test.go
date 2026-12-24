package indexer

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"testing"

	"github.com/metisl2/metis/protocol/bridge"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

// Only the verified dispatcher receipt is a candidate. A matching wire event
// at another address is ignored, and a missing source preimage stays pending.
func TestRefundCandidateRequiresBothChains(t *testing.T) {
	var vectors []struct {
		Canonical               hexutil.Bytes
		MessageID, SourceDomain common.Hash
	}
	input, err := os.ReadFile("../../spec/testvectors/bridge/asset.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(input, &vectors); err != nil {
		t.Fatal(err)
	}
	v := vectors[0]
	if len(v.Canonical) == 0 || v.MessageID == (common.Hash{}) {
		t.Fatal("missing asset vector")
	}
	d := common.HexToAddress("0x03")
	account := common.HexToAddress("0x04")
	event := make([]byte, 64)
	event[31] = 2

	log := &types.Log{Address: account, Topics: []common.Hash{bridge.CancelledEvent, v.MessageID}, Data: event}
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{log}}
	tx := types.NewTx(&types.LegacyTx{Gas: 21000})
	txs := types.Transactions{tx}
	h := &types.Header{Number: big.NewInt(31), TxHash: types.DeriveSha(txs, trie.NewStackTrie(nil))}
	x, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Close() }()
	b := x.db.NewBatch()
	defer func() { _ = b.Close() }()
	if found, err := indexRefunds(b, h, txs, types.Receipts{receipt}, d); err != nil || found {
		t.Fatal("foreign dispatcher", err)
	}
	log.Address = d
	if found, err := indexRefunds(b, h, txs, types.Receipts{receipt}, d); err != nil || !found {
		t.Fatal("missing genuine dispatcher event", err)
	}
	if err = b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if _, err = x.RefundCandidate(v.MessageID); !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("missing source must remain pending", err)
	}
	loc := binary.BigEndian.AppendUint64(bytes.Clone(v.SourceDomain[:]), 7)
	if err = x.db.Set(append([]byte("tree/message-id/"), v.MessageID[:]...), loc, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err = x.db.Set(domainKey("tree/envelope/", v.SourceDomain, 7), v.Canonical, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	c, err := x.RefundCandidate(v.MessageID)
	if err != nil || c.Dispatcher != d || c.TargetBlockHash != h.Hash() || c.TargetNumber != 31 || c.TransactionHash != tx.Hash() || !bytes.Equal(c.Envelope, v.Canonical) {
		t.Fatal(c, err)
	}
}
