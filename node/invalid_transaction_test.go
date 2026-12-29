package node

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestInvalidTransaction(t *testing.T) {
	var sample struct {
		Sender common.Address
		Rows   []struct {
			Name          string
			Raw           hexutil.Bytes
			MissingSender string
		}
	}
	data, err := os.ReadFile("../spec/testvectors/invalid-transaction.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &sample); err != nil || len(sample.Rows) != 4 {
		t.Fatal(err)
	}
	for _, row := range sample.Rows {
		t.Run(row.Name, func(t *testing.T) {
			f := newRequestNodes(t, testgenesis.Approved(t))
			t.Cleanup(func() { f.writeVector("TestInvalidTransaction" + row.Name + ".json") })
			parent := f.n.Head()
			evidence, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{row.Raw}})
			if err != nil {
				t.Fatal(err)
			}
			offer := attributedOffer(f, evidence, common.Hash{1})
			produce := func() ([]byte, error) {
				return f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: []consensus.Offer{offer}, OnPublicAuction: f.publish})
			}
			raw, err := produce()
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(raw)
			if err != nil || r.Decision.Predicate != 6 || r.Decision.Evidence.Variant != 0 || !bytes.Equal(r.OriginalInput, evidence) {
				t.Fatal("expected invalid transaction with None evidence", err)
			}
			f.installRecord(raw)
			head := f.n.Head()
			if head.H != 1 || head.E != parent.E || head.ExecutionHash != parent.ExecutionHash || head.ExecutionRoot != parent.ExecutionRoot || !f.n.native.Members[0].SlashRestricted {
				t.Fatal("incorrect execution or discipline")
			}
			if found, err := f.n.cl.Has(storage.CandidateKey(1)); err != nil || found {
				t.Fatal("unexpected candidate opening", err)
			}
			var witness consensus.Witness
			if err = rlp.DecodeBytes(f.steps[0].Witness, &witness); err != nil || len(witness.EL.State) == 0 {
				t.Fatal("missing failed read set", err)
			}
			fresh := installed(t, t.TempDir(), f.n.image)
			defer func() {
				if err := fresh.Close(); err != nil {
					t.Error(err)
				}
			}()
			hdr := fresh.CurrentHeader()
			db, err := fresh.ExecutionChain().StateAt(hdr.Root, hdr.Number, hdr.Time)
			if err != nil {
				t.Fatal(err)
			}
			tr, err := db.Database().OpenTrie(hdr.Root)
			if err != nil {
				t.Fatal(err)
			}
			var proof trienode.ProofList
			if err = tr.Prove(crypto.Keccak256(sample.Sender[:]), &proof); err != nil {
				t.Fatal(err)
			}
			leaf := proof[len(proof)-1]
			_, present := witness.EL.State[string(leaf)]
			required := row.MissingSender == "unproven"
			if present != required {
				t.Fatalf("unexpected sender read: %t", present)
			}
			if required {
				hash := crypto.Keccak256Hash(leaf)
				f.steps[0].RequiredNode = &hash
			}
			delete(witness.EL.State, string(leaf))
			check := func(missing bool) {
				t.Helper()
				damaged, err := rlp.EncodeToBytes(&witness)
				if err != nil {
					t.Fatal(err)
				}
				got, err := fresh.VerifyWitness(t.Context(), raw, damaged)
				if (err != nil) != missing || !missing && got != head {
					t.Fatal("wrong verdict with missing proof", err)
				}
			}
			check(required)
			witness.EL.State = nil
			check(true)
		})
	}
}

func invalidTransactions(f *requestHistory, raw ...[]byte) {
	f.t.Helper()
	input, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: raw})
	if err != nil {
		f.t.Fatal(err)
	}
	f.block(attributedOffer(f, input, common.Hash{1}))
	r, err := protocol.DecodeRecord(f.steps[len(f.steps)-1].Record)
	if err != nil || r.Decision.Predicate != protocol.InvalidTransactionPredicate {
		f.t.Fatal("missing transaction penalty", err)
	}
}

func TestInvalidTransactionPrefix(t *testing.T) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	parent := f.n.Head()
	db := f.el()
	slots, err := db.Database().OpenStorageTrie(parent.ExecutionRoot, hub, db.GetStorageRoot(hub), nil)
	if err != nil {
		t.Fatal(err)
	}
	// allocated() reads the packed cursor slot. Its zero value at Genesis
	// requires a proof of absence even though the caller discards the result.
	slot := common.Hash{31: execution.HubCursorSlot}
	var proof trienode.ProofList
	if err := slots.Prove(crypto.Keccak256(slot[:]), &proof); err != nil || len(proof) == 0 || db.GetState(hub, slot) != (common.Hash{}) {
		t.Fatal("missing parent cursor proof", err)
	}
	read := f.tx(3, hub, 0, "allocated")
	revert := f.signedTx(3, hub, 0, []byte{0xff})
	invalidTransactions(f, read, revert, read, []byte{0xff})
	if f.n.head.E != 0 {
		t.Fatal("prefix persisted")
	}
	step := &f.steps[0]
	var w consensus.Witness
	if err := rlp.DecodeBytes(step.Witness, &w); err != nil {
		t.Fatal(err)
	}
	required := proof[len(proof)-1]
	hash := crypto.Keccak256Hash(required)
	if _, ok := w.EL.State[string(required)]; !ok {
		t.Fatal("prefix omitted the read-only Hub proof", hash)
	}
	step.RequiredNode = &hash
	delete(w.EL.State, string(required))
	bad, err := rlp.EncodeToBytes(&w)
	if err != nil {
		t.Fatal(err)
	}
	verifier := installed(t, t.TempDir(), f.n.image)
	t.Cleanup(func() {
		if err := verifier.Close(); err != nil {
			t.Error(err)
		}
	})
	_, err = verifier.VerifyWitness(t.Context(), step.Record, bad)
	missing, ok := errors.AsType[*trie.MissingNodeError](err)
	if !ok || missing.NodeHash != hash || verifier.Head() != parent {
		t.Fatalf("expected missing Hub node %s without a successor, got %v", hash, err)
	}
	if got, err := verifier.VerifyWitness(t.Context(), step.Record, step.Witness); err != nil || got != f.n.Head() {
		t.Fatal("complete prefix retry", err)
	}
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1, Transactions: [][]byte{read, revert}}})
	if f.n.head.E != 1 {
		t.Fatal("prefix did not replay after discipline")
	}
	f.recordKeyRevealAuthRoots()
}

// The logical state reader still serves the Hub slot. Only the independent
// trie opening used by geth's witness prefetcher fails.
type unavailableStorageTrie struct {
	elstate.Database
	address common.Address
}

func (db unavailableStorageTrie) OpenStorageTrie(stateRoot common.Hash, address common.Address, root common.Hash, parent elstate.Trie) (elstate.Trie, error) {
	if address == db.address && parent == nil {
		return nil, errors.New("storage trie unavailable during witness collection")
	}
	return db.Database.OpenStorageTrie(stateRoot, address, root, parent)
}

func TestInvalidTransactionWitnessBeforeSigning(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	hub := f.n.frozen.Hub
	read := f.tx(3, hub, 0, "allocated")
	original, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{read, read}})
	if err != nil {
		t.Fatal(err)
	}
	parent := f.n.Head()
	production := Production{Offers: []consensus.Offer{attributedOffer(f, original, common.Hash{1})}, OnPublicAuction: f.publish}
	database := f.n.db
	f.n.db = unavailableStorageTrie{database, hub}
	raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, production)
	if _, missing := errors.AsType[*trie.MissingNodeError](err); !missing || len(raw) != 0 {
		t.Fatalf("incomplete witness reached Result signing: bytes=%d err=%v", len(raw), err)
	}
	if signed, err := f.val.HasSignedResult(parent.H + 1); err != nil || signed || f.n.Head() != parent {
		t.Fatalf("incomplete witness changed the parent or signed a result: signed=%t err=%v", signed, err)
	}
	duty, err := f.val.AuctionDuty(parent.H+1, protocol.FirstAttempt)
	if err != nil || duty.Selection == nil {
		t.Fatal("lost selected duty", err)
	}
	f.n.db = database
	raw, err = f.n.ProduceBlock(t.Context(), &f.clock, f.val, production)
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil || record.Decision.Predicate != protocol.InvalidTransactionPredicate || record.Selection != duty.Selection.Record.Selection || !bytes.Equal(record.OriginalInput, original) {
		t.Fatal("retry did not verify the same selected candidate", err)
	}
	f.installRecord(raw)
	if f.n.Head().H != parent.H+1 || f.n.Head().ExecutionRoot != parent.ExecutionRoot {
		t.Fatal("penalty retry changed execution")
	}
}

func TestInvalidTransactionAncestor(t *testing.T) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	f.normal()
	f.normal()
	// Discard BLOCKHASH(0), then exhaust the second creation's gas. Both transactions are admissible.
	read := f.resourceTx(0, 5_000_000, nil, common.FromHex("0x5f405000"))
	exhaust := f.resourceTx(1, 500_000, nil, common.FromHex("0x5b5f56"))
	txs := [][]byte{read, exhaust, f.resourceTx(3, 100_000, nil, nil), {0xff}}
	q := protocol.Quote{BidGwei: 2, Transactions: txs}
	o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.n.PreExecuteNormal(t.Context(), &o, 0, &q)
	var failure *execution.TransactionError
	if !errors.As(err, &failure) || failure.Index != 2 || !errors.Is(err, core.ErrNonceTooHigh) {
		t.Fatal("unexpected first fault", err)
	}
	before := f.n.Head()
	invalidTransactions(f, txs...)
	var witness consensus.Witness
	if err := rlp.DecodeBytes(f.steps[2].Witness, &witness); err != nil || len(witness.EL.Headers) < 3 || f.n.Head().ExecutionRoot != before.ExecutionRoot {
		t.Fatal("failed transaction ancestry", err)
	}
	verifier := installed(t, t.TempDir(), f.n.image)
	defer func() {
		if err := verifier.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, step := range f.steps[:2] {
		if err := verifier.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
	}
	witness.EL.Headers = witness.EL.Headers[:1]
	bad, err := rlp.EncodeToBytes(&witness)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.VerifyWitness(t.Context(), f.steps[2].Record, bad); err == nil || err.Error() != "missing BLOCKHASH ancestor in execution witness" || verifier.Head() != before {
		t.Fatalf("unproven ancestor: %v", err)
	}
	if got, err := verifier.VerifyWitness(t.Context(), f.steps[2].Record, f.steps[2].Witness); err != nil || got != f.n.Head() {
		t.Fatal("original witness retry", err)
	}
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1, Transactions: txs[:2]}})
	f.recordKeyRevealAuthRoots()
}

func TestInvalidTransactionFunding(t *testing.T) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{67}, 32))
	if err != nil {
		t.Fatal(err)
	}
	account := crypto.PubkeyToAddress(key.PublicKey)
	if !f.el().GetBalance(account).IsZero() {
		t.Fatal("expected unfunded sender")
	}
	to := common.Address{1}
	fund := f.signedTx(3, account, 40_000_000, nil)
	spend := f.signedTx(67, to, 1, nil)
	chain := uint256.MustFromBig(f.n.config.ChainID)
	// A stale authorization is skipped, leaving the sender's nonce at one.
	auth, err := types.SignSetCode(key, types.SetCodeAuthorization{ChainID: *chain, Address: to, Nonce: 0})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := types.SignNewTx(fixtureFor(f.other).key, types.LatestSigner(f.n.config), &types.SetCodeTx{
		ChainID: chain, Nonce: 1, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2_000_000_000),
		Gas: 500_000, To: account, Value: uint256.NewInt(0), AuthList: []types.SetCodeAuthorization{auth},
	})
	if err != nil {
		t.Fatal(err)
	}
	skipped, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	missing := f.signedTx(68, to, 0, nil)
	txs := [][]byte{fund, spend, skipped, missing}
	o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.n.PreExecuteNormal(t.Context(), &o, 0, &protocol.Quote{BidGwei: 2, Transactions: txs})
	var failure *execution.AdmissionFailure
	if !errors.As(err, &failure) || failure.Index != 3 || failure.Err.Error() != "insufficient DA balance" {
		t.Fatal("wrong first fault", err)
	}
	invalidTransactions(f, txs...)
	if !f.el().GetBalance(account).IsZero() || f.el().GetNonce(account) != 0 {
		t.Fatal("persisted prefix")
	}
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1, Transactions: txs[:3]}})
	if db := f.el(); db.GetBalance(account).IsZero() || db.GetNonce(account) != 1 || len(db.GetCode(account)) != 0 {
		t.Fatal("funding, spend or skipped authorization differs")
	}
	f.recordKeyRevealAuthRoots()
}

func TestInvalidTransactionFIFO(t *testing.T) {
	f := identityPaymentParent(t)
	parent := f.n.Head()
	meta, custody := f.n.native.Ledger.Meta, f.n.native.Custody
	f.nonce[3]++
	invalidTransactions(f, f.signedTx(3, common.Address{1}, 0, nil))
	if f.n.native.Ledger.Meta != meta || f.n.native.Custody.UnpaidPrincipalGwei != custody.UnpaidPrincipalGwei || f.n.Head().ExecutionRoot != parent.ExecutionRoot {
		t.Fatal("failed prefix changed FIFO")
	}
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}})
	if len(f.steps[5].Withdrawals) != 16 || f.n.native.Custody.UnpaidPrincipalGwei != 0 || f.n.native.Ledger.Meta.Head != 32 {
		t.Fatal("unpaid FIFO")
	}
	for i, w := range f.steps[5].Withdrawals {
		if w.Index != uint64(16+i) || w.Address != f.Manifest.Sequencers[2+i].Owner {
			t.Fatal("wrong withdrawal order", w)
		}
	}

	// At H5 every historical row is needed by the FIFO. After H6 pays it,
	// member 2 still exists under the authenticated parent but H7 does not
	// read it. Build a second opening including that genuine historical row.
	before := f.n.native
	raw, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{f.signedTx(3, common.Address{1}, 0, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	f.block(f.committedCandidate(1, f.other, raw, common.Hash{1}))
	step := &f.steps[6]
	record, err := protocol.DecodeRecord(step.Record)
	if err != nil || record.Decision.Predicate != protocol.InvalidTransactionPredicate {
		t.Fatal("expected second admission failure", err)
	}
	var w consensus.Witness
	if err := rlp.DecodeBytes(step.Witness, &w); err != nil {
		t.Fatal(err)
	}
	rows, err := before.WitnessParent(nil)
	if err != nil {
		t.Fatal(err)
	}
	member, found, err := before.MemberAt(2)
	if err != nil || !found || !member.Exited {
		t.Fatal("missing paid historical recipient", err)
	}
	rows.Members[2] = member
	values, err := consensus.NativeValues(rows)
	if err != nil || len(values) != len(w.NativeValues)+1 {
		t.Fatal("expected one additional member", err)
	}
	paths := make([]protocol.Hash, len(w.Proof.Leaves))
	for i, leaf := range w.Proof.Leaves {
		paths[i] = leaf.Path
	}
	w.NativeValues = values
	w.Proof, err = rows.SnapshotProof(nil, paths...)
	if err != nil {
		t.Fatal(err)
	}
	step.UnusedMemberWitness, err = rlp.EncodeToBytes(&w)
	if err != nil {
		t.Fatal(err)
	}
}

// A failed execution has PoP obligations but cannot consume an enrollment or
// supply the key dictionary. The first NORMAL references B before A.
func TestInvalidTransactionReveal(t *testing.T) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	net := f.n.image.NetworkInstanceID()
	key := func(i byte) *ecdsa.PrivateKey {
		k, err := crypto.ToECDSA(common.LeftPadBytes([]byte{i}, 32))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	id := func(i byte) protocol.Hash {
		k := protocol.SigningKey{Algorithm: protocol.MLDSA65Algorithm, PublicKey: testkeys.PublicKey(key(i))}
		return k.ID(protocol.NetworkInstanceID(net))
	}
	b, a := byte(10), byte(11)
	x, y := id(b), id(a)
	if bytes.Compare(x[:], y[:]) < 0 {
		b, a = a, b
	}
	txs := [][]byte{f.tx(3, crypto.PubkeyToAddress(key(4).PublicKey), 40_000_000, "")}
	txs = append(txs, f.createSequencer(40, b, 1000)...)
	txs = append(txs, f.createSequencer(41, a, 1000)...)
	f.normal(txs...)
	both := []revealFixture{f.reveal(1, key(b)), f.reveal(2, key(a))}
	refs, sidecars := revealInputs(t, net, both[:1])
	input, err := protocol.MarshalSSZ(&protocol.CandidateInput{KeyReveals: refs, Transactions: [][]byte{txs[0]}})
	if err != nil {
		t.Fatal(err)
	}
	f.block(f.committedCandidate(1, f.other, input, common.Hash{}, sidecars...))
	r, err := protocol.DecodeRecord(f.steps[1].Record)
	if err != nil || r.Decision.Predicate != 6 || len(r.KeyRevealWitnesses) != 1 {
		t.Fatal("expected ID 6 with one authenticated reveal", err)
	}
	if _, err := f.n.native.PendingKeyRequest(1); err != nil {
		t.Fatal("invalid candidate consumed B", err)
	}
	f.withReveals(both)
	f.recordKeyRevealAuthRoots()
	schedule, root := f.n.image.Schedule, f.n.image.GenesisAnchorRoot()
	for i := 1; i <= 2; i++ {
		records := [][]byte{f.steps[1].Record, f.steps[2].Record}
		m, blobs, err := da.BuildBatch(records[:i], schedule, root, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, dict, err := da.RecoverBatchWithKeys(m, blobs, nil, schedule, root)
		if err != nil || len(rows) != i || len(dict) != 2*(i-1) {
			t.Fatal("dictionary counted a failed reference", len(dict), err)
		}
		for j, row := range rows {
			obligations, err := row.KeyRevealAuthStatements()
			if err != nil || len(obligations) != j+1 || obligations[0].Context.KeyID != id(b) || j == 1 && obligations[1].Context.KeyID != id(a) {
				t.Fatal("PoP order", err)
			}
		}
		if _, err := rows[0].OpenNative(nil); rows[0].Kind() != protocol.InvalidPayload || rows[0].TailLen() != 74 || err == nil {
			t.Fatal("incomplete projection")
		}
		if _, err := rows[0].OpenNative(input[:len(input)-1]); err == nil {
			t.Fatal("truncated private input")
		}
		t.Logf("H2-H%d L=%d dict=%d ID6 original=%d public=%d", i+1, m.EncodedLength, len(dict), len(input), rows[0].SizeSSZ())
	}
}

// TestInvalidCandidateWindow exports two settlement ranges followed by the
// full default signature retention window. H99 alone has a failed transaction.
func TestInvalidCandidateWindow(t *testing.T) {
	dir := os.Getenv("METIS_INVALID_WINDOW")
	if dir == "" {
		t.Skip("requires an isolated settlement fixture")
	}
	f := newRequestNodes(t, testgenesis.Approved(t))
	f.nonce[3]++
	evidence, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{f.signedTx(3, common.Address{1}, 0, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	for h := uint64(1); h <= 200+da.DefaultSignatureHistory; h++ {
		offer := consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1}}
		if h == 99 {
			offer = attributedOffer(f, evidence, common.Hash{1})
		}
		raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: []consensus.Offer{offer}, OnPublicAuction: f.publish})
		if err != nil {
			t.Fatalf("produce H%d: %v", h, err)
		}
		if err = f.n.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil || h == 99 && r.Decision.Predicate != protocol.InvalidTransactionPredicate || h != 99 && protocol.CommitResult(r.Header.Kind) != protocol.Normal {
			t.Fatal("unexpected outcome", h, err)
		}
		bundle, err := f.n.ExportBundle(h)
		if err != nil {
			t.Fatal(err)
		}
		prefix := filepath.Join(dir, strconv.FormatUint(h, 10))
		for ext, data := range map[string][]byte{".ssz": raw, ".witness.rlp": bundle.Witness} {
			if err = os.WriteFile(prefix+ext, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if h != 99 {
			header, err := rlp.EncodeToBytes(f.n.CurrentHeader())
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(prefix+".header.rlp", header, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if h%100 == 0 || h == 200+da.DefaultSignatureHistory {
			t.Logf("H%d E%d", h, f.n.Head().E)
		}
	}
}

// Two distinct winners on the standard Genesis each forfeit 50 bps of
// 21,000 Gwei. The second simulation sees the first pending 107 Gwei,
// but the EL can settle the combined 213 Gwei only once.
func TestInvalidTransactionSettlement(t *testing.T) {
	f := newRequestHistory(t, testgenesis.Approved(t))
	initial := f.n.Head()
	box, err := f.n.InstalledOutbox(initial)
	if err != nil {
		t.Fatal(err)
	}
	treasury := f.n.frozen.Treasury
	before := f.el().GetBalance(treasury)
	f.nonce[3]++
	payload, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{f.signedTx(3, common.Address{1}, 0, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	want := f.n.native.Custody
	for i, offer := range []consensus.Offer{attributedOffer(f, payload, common.Hash{1}), f.committedCandidate(1, f.other, payload, common.Hash{1})} {
		f.block(offer)
		r, err := protocol.DecodeRecord(f.steps[i].Record)
		if err != nil || r.Decision.Predicate != 6 || r.Winner.Bid.SequencerIndex != uint64(i) {
			t.Fatal("wrong penalty", err)
		}
		price := []uint64{2, 1}[i]
		want.BidBalanceGwei -= price
		want.BondGwei -= 105
		want.PendingPenaltyGwei += 105 + price
		m := f.replica.native.Members[uint64(i)]
		if f.replica.native.Custody != want || !m.SlashRestricted || m.JailUntil != 0 || m.ActiveGwei != 20_895 || m.BidBalanceGwei != 20_000-price {
			t.Fatal("unbalanced penalty", i, f.replica.native.Custody, m.Bond)
		}
		h := f.n.Head()
		current, err := f.n.InstalledOutbox(h)
		if err != nil || current != box || h.H != uint64(i+1) || h.E != initial.E || h.ExecutionRoot != initial.ExecutionRoot || h.ExecutionHash != initial.ExecutionHash || !f.el().GetBalance(treasury).Eq(before) {
			t.Fatal("discarded execution changed the ledger", err)
		}
	}
	after := new(uint256.Int).Add(before, uint256.NewInt(213*params.GWei))
	for range 2 {
		f.selfBuild()
		if !f.el().GetBalance(treasury).Eq(after) || f.replica.native.Custody.PendingPenaltyGwei != 0 {
			t.Fatal("incorrect or repeated settlement")
		}
	}
	f.recordKeyRevealAuthRoots()
}
