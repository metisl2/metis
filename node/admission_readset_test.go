package node

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
)

// Deploy a contract whose constructor populates the same slots its runtime reads.
func storageReadInit(first, slots uint16) []byte {
	var init, code []byte
	for i := range slots {
		key := first + i
		init = append(init, byte(vm.PUSH1), 1, byte(vm.PUSH2))
		init = binary.BigEndian.AppendUint16(init, key)
		init = append(init, byte(vm.SSTORE))
		code = append(code, byte(vm.PUSH2))
		code = binary.BigEndian.AppendUint16(code, key)
		code = append(code, byte(vm.SLOAD), byte(vm.POP))
	}
	// PUSH2 length, PUSH2 runtime offset, PUSH0, CODECOPY, PUSH2 length, PUSH0, RETURN
	offset := len(init) + 13
	init = append(init, byte(vm.PUSH2))
	init = binary.BigEndian.AppendUint16(init, uint16(len(code)))
	init = append(init, byte(vm.PUSH2))
	init = binary.BigEndian.AppendUint16(init, uint16(offset))
	init = append(init, byte(vm.PUSH0), byte(vm.CODECOPY), byte(vm.PUSH2))
	init = binary.BigEndian.AppendUint16(init, uint16(len(code)))
	init = append(init, byte(vm.PUSH0), byte(vm.RETURN))
	return append(init, code...)
}

func TestAdmissionStateShardResources(t *testing.T) {
	dir := os.Getenv("METIS_ADMISSION_RESOURCE_DIR")
	if dir == "" {
		t.Skip("set METIS_ADMISSION_RESOURCE_DIR to export the large State input")
	}
	const contracts, slotsPerContract = 4, 256
	f := newOutboxHistory(t, false)
	fixtureFor(f.other).source = fixtureFor(f.seq).source
	start := f.n.CurrentArchiveCursor()
	creator := crypto.PubkeyToAddress(fixtureFor(f.other).key.PublicKey)
	// Deploy in separate transactions to respect the execution gas cap.
	var addresses [contracts]common.Address
	var creations [][]byte
	for i := range addresses {
		addresses[i] = crypto.CreateAddress(creator, uint64(i))
		creations = append(creations, f.resourceTx(uint64(i), 80_000_000, nil, storageReadInit(uint16(i*slotsPerContract), slotsPerContract)))
	}
	f.normal(creations...)
	receipts, err := f.n.ExecutionChain().BlockFeeReceipts(f.n.CurrentHeader())
	if err != nil || len(receipts) != contracts {
		t.Fatal("storage setup receipt count", len(receipts), err)
	}
	for i, addr := range addresses {
		r := receipts[i].Receipt
		if r.Status != types.ReceiptStatusSuccessful || r.ContractAddress != addr {
			t.Fatalf("storage setup %d status %d gas %d", i, r.Status, r.GasUsed)
		}
	}

	// The prefix cycles across all four storage tries. The last nonce is one too high.
	parent := f.n.Head()
	q := protocol.Quote{BidGwei: 2}
	padding := make([]byte, 128900)
	for i := range 65 {
		q.Transactions = append(q.Transactions, f.resourceTx(uint64(i+contracts), 9_000_000, &addresses[i%contracts], padding))
	}
	size, err := protocol.SizeSSZ(&q.CandidateInput)
	if err != nil {
		t.Fatal(err)
	}
	q.Transactions[64] = f.resourceTx(64+contracts+1, 9_000_000, &addresses[0], make([]byte, len(padding)+protocol.MaxCandidateBytes-size))
	raw, err := protocol.MarshalSSZ(&q.CandidateInput)
	if err != nil || len(raw) != protocol.MaxCandidateBytes {
		t.Fatal("candidate extent", len(raw), err)
	}
	o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	_, err = f.n.PreExecuteNormal(t.Context(), &o, 0, &q)
	var fault *execution.TransactionError
	if !errors.As(err, &fault) || fault.Index != 64 || !errors.Is(err, core.ErrNonceTooHigh) {
		t.Fatal("expected final nonce fault", err)
	}
	admission := time.Since(begin)
	f.block(attributedOffer(f, raw, common.Hash{1}))
	step := f.steps[2]
	rec, err := protocol.DecodeRecord(step.Record)
	if err != nil || rec.Decision.Predicate != protocol.InvalidTransactionPredicate || f.n.Head().ExecutionRoot != parent.ExecutionRoot {
		t.Fatal("wrong penalty", err)
	}
	var w consensus.Witness
	if err := rlp.DecodeBytes(step.Witness, &w); err != nil {
		t.Fatal(err)
	}
	disk := w.EL.MakeHashDB()
	defer func() {
		if err := disk.Close(); err != nil {
			t.Error(err)
		}
	}()
	trie := triedb.NewDatabase(disk, triedb.HashDefaults)
	defer func() {
		if err := trie.Close(); err != nil {
			t.Error(err)
		}
	}()
	state, err := elstate.New(parent.ExecutionRoot, elstate.NewDatabase(trie, elstate.NewCodeDB(disk)))
	if err != nil {
		t.Fatal(err)
	}
	for i, addr := range addresses {
		for j := range slotsPerContract {
			key := common.BigToHash(big.NewInt(int64(i*slotsPerContract + j)))
			if state.GetState(addr, key) != (common.Hash{31: 1}) || state.Error() != nil {
				t.Fatal("missing authenticated read", addr, key, state.Error())
			}
		}
	}
	t.Logf("candidate %d bytes, 64 valid calls, %d distinct slots, fault at 64, witness %d bytes, %d trie nodes, admission %s", len(raw), slotsPerContract*contracts, len(step.Witness), len(w.EL.State), admission)
	// Queue a NORMAL in the next Batch to verify continuity across the penalty.
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}})
	var rows []json.RawMessage
	var heads []protocol.Head
	for h := start.Head.H; h <= f.n.Head().H; h++ {
		r, err := f.n.Records().InstalledNativeReplay(h)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := f.n.History().WriteTransition(t.Context(), &buf, &r); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, buf.Bytes())
		head, err := f.n.Records().InstalledHeadAt(h)
		if err != nil {
			t.Fatal(err)
		}
		heads = append(heads, head)
	}
	out, err := os.Create(filepath.Join(dir, "resource.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := out.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := json.NewEncoder(out).Encode(struct {
		Parent                             protocol.Head
		Domain, Applied, OriginStorageRoot common.Hash
		Rows                               []json.RawMessage
		Heads                              []protocol.Head
	}{start.Head, f.n.frozen.OutboxDomain, start.Applied, start.OriginStorageRoot, rows, heads}); err != nil {
		t.Fatal(err)
	}
}
