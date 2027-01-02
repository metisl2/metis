package node

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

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
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

func TestInvalidTransactionRecovery(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	tx := f.signedTx(3, common.Address{1}, 1, nil)
	input, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{tx, tx, {0xff}}})
	if err != nil {
		t.Fatal(err)
	}
	parent := f.n.Head()
	f.block(attributedOffer(f, input, common.Hash{1}))
	f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1, CandidateInput: protocol.CandidateInput{Transactions: [][]byte{tx}}}})
	schedule, root := f.n.image.Schedule, f.n.image.GenesisAnchorRoot()
	m, blobs, err := da.BuildBatch([][]byte{f.steps[0].Record, f.steps[1].Record}, schedule, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := da.RecoverBatch(m, blobs, schedule, root)
	if err != nil || len(rows) != 2 || rows[0].Decision().Predicate != 6 || !bytes.Equal(rows[0].OriginalInput, input) {
		t.Fatal("expected ID 6 and complete original", err)
	}
	recovered := installed(t, t.TempDir(), f.n.image)
	t.Cleanup(func() { _ = recovered.Close() })
	// Even a suffix after the first bad transaction is part of the signed object.
	corrupt := rows[0]
	corrupt.OriginalInput = bytes.Clone(corrupt.OriginalInput)
	corrupt.OriginalInput[len(corrupt.OriginalInput)-1] ^= 1
	if err := recovered.ApplyAcceptedReplay(t.Context(), &corrupt); err == nil || recovered.Head() != parent {
		t.Fatal("accepted a different suffix", err)
	}
	wrongPrice := rows[0]
	wrongPrice.DAGasPrice++
	if err := recovered.ApplyAcceptedReplay(t.Context(), &wrongPrice); !errors.Is(err, consensus.ErrDAGasPrice) || recovered.Head() != parent {
		t.Fatal("unverified parent price", err)
	}
	// Recompute the body root so neither a stale commitment nor an invalid
	// charged CL state can account for rejection of a lower-priority claim.
	for _, predicate := range []uint8{consensus.InvalidExecutionBlockSize, consensus.InvalidExecutionHash} {
		wrong := rows[0]
		build, _ := wrong.Auction()
		build.Decision.Predicate = predicate
		wrong.ResultBody, err = build.Body(wrong.DAGasPrice)
		if err != nil {
			t.Fatal(err)
		}
		wrong.Header.BodyRoot, err = wrong.BodyRoot()
		if err != nil {
			t.Fatal(err)
		}
		if err := recovered.ApplyAcceptedReplay(t.Context(), &wrong); err == nil || err.Error() != "result predicate differs from replay" || recovered.Head() != parent {
			t.Fatal("accepted a lower-priority predicate", predicate, err)
		}
	}
	for i := range rows {
		if err := recovered.ApplyAcceptedReplay(t.Context(), &rows[i]); err != nil {
			t.Fatal(err)
		}
		if i == 0 && (recovered.Head().ExecutionRoot != parent.ExecutionRoot || recovered.native.Custody.PendingPenaltyGwei != 107) {
			t.Fatal("prefix leaked or penalty missing")
		}
	}
	if recovered.Head() != f.n.Head() || recovered.native.Custody.PendingPenaltyGwei != 0 {
		t.Fatal("recovered successor differs")
	}
}

func TestInvalidTransaction(t *testing.T) {
	var sample struct {
		Sender common.Address
		Rows   []struct {
			Name          string
			First         string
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
			r := f.transactionPenalty(attributedOffer(f, evidence, common.Hash{1}), 0, row.First)
			if r.Decision.Evidence.Variant != 0 || !bytes.Equal(r.OriginalInput, evidence) {
				t.Fatal("expected invalid transaction with None evidence")
			}
			f.recordKeyRevealAuthRoots()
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
			check := func(missing *common.Hash) {
				t.Helper()
				damaged, err := rlp.EncodeToBytes(&witness)
				if err != nil {
					t.Fatal(err)
				}
				got, err := fresh.VerifyWitness(t.Context(), f.steps[0].Record, damaged)
				if fresh.Head() != parent {
					t.Fatal("witness verification advanced the parent")
				}
				if missing == nil {
					if err != nil || got != head {
						t.Fatal("unread sender proof changed the verdict", err)
					}
				} else if node, ok := errors.AsType[*trie.MissingNodeError](err); !ok || node.NodeHash != *missing {
					t.Fatalf("expected missing trie node %s, got %v", *missing, err)
				}
			}
			check(f.steps[0].RequiredNode)
			witness.EL.State = nil
			check(&parent.ExecutionRoot)
		})
	}
}

// The penalty root does not commit to the first fault. Check both replay
// paths against the scenario's expectation on the same pre-penalty parent.
func (f *requestHistory) transactionPenalty(offer consensus.Offer, index int, reason string) *protocol.Record {
	f.t.Helper()
	parent := f.replica.fork()
	f.block(offer)
	r, err := protocol.DecodeRecord(f.steps[len(f.steps)-1].Record)
	if err != nil || r.Decision.Predicate != protocol.InvalidTransactionPredicate {
		f.t.Fatal("missing transaction penalty", err)
	}
	check := func(mode string, got consensus.Successor, err error) {
		f.t.Helper()
		if err != nil || got.Head != f.n.Head() {
			f.t.Fatalf("%s replay at H%d: wrong successor: %v", mode, r.Header.Height, err)
		}
		prefix := got.Execution.Prefix()
		if prefix == nil || prefix.Failure == nil || got.Execution.Executed() != nil {
			f.t.Fatalf("%s replay at H%d: expected only a rejected prefix", mode, r.Header.Height)
		}
		if fault := prefix.Failure; fault.Index != index || fault.Reason != reason {
			f.t.Fatalf("%s replay at H%d: first fault (%d, %q), want (%d, %q)", mode, r.Header.Height, fault.Index, fault.Reason, index, reason)
		}
	}
	signed, err := parent.verificationRound().Verify(f.t.Context(), r)
	check("signed", signed.Successor, err)
	input, err := r.ReplayInputs()
	if err != nil {
		f.t.Fatal(err)
	}
	conditional, err := parent.verificationRound().ReplayConditional(f.t.Context(), &input)
	check("conditional", conditional, err)
	return r
}

func invalidTransactions(f *requestHistory, index int, reason string, raw ...[]byte) {
	f.t.Helper()
	input, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: raw})
	if err != nil {
		f.t.Fatal(err)
	}
	f.transactionPenalty(attributedOffer(f, input, common.Hash{1}), index, reason)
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
	invalidTransactions(f, 2, "nonce", read, revert, read, []byte{0xff})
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
	if err := verifier.Import(t.Context(), step.Record); err != nil {
		t.Fatal(err)
	}
	// A genuine signed Bid and a valid slash root cannot turn the legal
	// prefix (including REVERT) into an admission failure.
	second := &f.steps[1]
	valid, err := protocol.DecodeRecord(second.Record)
	if err != nil {
		t.Fatal(err)
	}
	penalty, err := verifier.native.ApplyDiscipline(valid.Winner.Bid.SequencerIndex, valid.Winner.Bid.Amount, valid.Header.Time, protocol.InvalidPayload)
	if err != nil {
		t.Fatal(err)
	}
	valid.Header.Kind = uint8(protocol.InvalidPayload)
	valid.Header.ExecutionHash = verifier.Head().ExecutionHash
	valid.Header.ConsensusRoot = common.Hash(penalty.Tree.Root())
	valid.Decision.Predicate = consensus.InvalidTransaction
	valid.Header.BodyRoot, err = valid.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	valid.Signature = auctionTestSignature(t, f.val, protocol.ResultSigning, &valid.Header)
	second.FalseTransactionPenalty, err = protocol.MarshalSSZ(valid)
	if err != nil {
		t.Fatal(err)
	}
	before := verifier.Head()
	if err := verifier.Import(t.Context(), second.FalseTransactionPenalty); err == nil || err.Error() != "valid candidate claimed invalid" || verifier.Head() != before {
		t.Fatal("false transaction penalty", err)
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

func TestInvalidTransactionSealedRecovery(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	parent := f.n.Head()
	hub := f.n.frozen.Hub
	read := f.tx(3, hub, 0, "allocated")
	original, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{read, read, {0xff}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	v := validatorSigner(t, dir, 1)
	interruptResultReservation(t, f.n, f.publish, &f.clock, v, attributedOffer(f, original, common.Hash{1}))
	header, materials, err := v.Intent(1, protocol.ResultSigning)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := rolesigner.DecodeResultMaterials(header, materials)
	if err != nil || sealed.Record.Decision.Predicate != consensus.InvalidTransaction || !bytes.Equal(sealed.Record.OriginalInput, original) {
		t.Fatal("missing transaction duty", err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	v = validatorSigner(t, dir, 1)
	defer func() { _ = v.Close() }()
	recoverResult := func() ([]byte, error) {
		return f.n.ProduceBlock(t.Context(), &f.clock, v, Production{})
	}
	database := f.n.db
	f.n.db = unavailableStorageTrie{database, hub}
	raw, err := recoverResult()
	if _, missing := errors.AsType[*trie.MissingNodeError](err); !missing || len(raw) != 0 || f.n.Halted() || f.n.Head() != parent {
		t.Fatal("sealed duty skipped verification or lost retry", err)
	}
	if signed, err := v.HasSignedResult(1); err != nil || signed {
		t.Fatal("signed without required storage proof", err)
	}
	f.n.db = database
	raw, err = recoverResult()
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil || r.Header != sealed.Record.Header || !bytes.Equal(r.OriginalInput, original) || !r.Decision.Equal(sealed.Record.Decision) {
		t.Fatal("sealed penalty changed on recovery", err)
	}
	if err := v.CheckInstalledDecision(r); err != nil {
		t.Fatal(err)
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
	invalidTransactions(f, 2, "nonce", txs...)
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
	invalidTransactions(f, 3, "DA balance", txs...)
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
	invalidTransactions(f, 0, "nonce", f.signedTx(3, common.Address{1}, 0, nil))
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
	cursor := f.n.CurrentArchiveCursor()
	round := f.n.round()
	raw, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{f.signedTx(3, common.Address{1}, 0, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	record := f.transactionPenalty(f.committedCandidate(1, f.other, raw, common.Hash{1}), 0, "nonce")
	step := &f.steps[6]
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
	tracked, err := w.NativeParent(f.n.image)
	if err != nil {
		t.Fatal(err)
	}
	round.Native = &tracked
	checked, err := round.Verify(t.Context(), record)
	if err != nil {
		t.Fatal(err)
	}
	w.NativeValues = values
	w.Proof, err = rows.SnapshotProof(&checked.Native)
	if err != nil {
		t.Fatal(err)
	}
	f.recordKeyRevealAuthRoots()
	step.UnusedMemberWitness, err = rlp.EncodeToBytes(&w)
	if err != nil {
		t.Fatal(err)
	}
	extra := storage.ReplayBundle{Witness: step.UnusedMemberWitness}
	history := f.n.History()
	if got, _, err := history.AdvanceArchiveCursor(t.Context(), cursor, record, extra); !errors.Is(err, consensus.ErrWitnessMemberSet) || got != cursor {
		t.Fatalf("signed replay with unused FIFO member: %v", err)
	}
	input, err := record.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := history.AdvanceProvenArchiveCursor(t.Context(), cursor, &input, extra); !errors.Is(err, consensus.ErrWitnessMemberSet) || got != cursor {
		t.Fatalf("conditional replay with unused FIFO member: %v", err)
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
	r := f.transactionPenalty(f.committedCandidate(1, f.other, input, common.Hash{}, sidecars...), 0, "nonce")
	if len(r.KeyRevealWitnesses) != 1 {
		t.Fatal("expected ID 6 with one authenticated reveal")
	}
	if _, err := f.n.native.PendingKeyRequest(1); err != nil {
		t.Fatal("invalid candidate consumed B", err)
	}
	f.withReveals(both)
	f.recordKeyRevealAuthRoots()
	checkCommitmentOnlyKeyReplay(t, f, both)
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
		if _, err := rows[0].CheckPayload(); err != nil || !bytes.Equal(rows[0].OriginalInput, input) || !sameReplayBytes(rows[0].ReplayRecord, records[0]) {
			t.Fatal("DA did not preserve the full penalty input", err)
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
		r := f.transactionPenalty(offer, 0, "nonce")
		if r.Winner.Bid.SequencerIndex != uint64(i) {
			t.Fatal("wrong penalty winner")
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

func TestAdmissionAtCandidateLimit(t *testing.T) {
	for _, bad := range []int{0, 64} {
		t.Run(strconv.Itoa(bad), func(t *testing.T) {
			f := newOutboxHistory(t, false)
			parent := f.n.Head()
			cursor := f.n.CurrentArchiveCursor()
			to := common.HexToAddress("0xb001")
			q := protocol.Quote{BidGwei: 2}
			for i := range 65 {
				nonce := uint64(i)
				if i == bad {
					nonce++
				}
				q.Transactions = append(q.Transactions, f.resourceTx(nonce, 9_000_000, &to, make([]byte, 128900)))
			}
			size, err := protocol.SizeSSZ(&q.CandidateInput)
			if err != nil {
				t.Fatal(err)
			}
			last := uint64(64)
			if bad == 64 {
				last++
			}
			q.Transactions[64] = f.resourceTx(last, 9_000_000, &to, make([]byte, 128900+protocol.MaxCandidateBytes-size))
			raw, err := protocol.MarshalSSZ(&q.CandidateInput)
			if err != nil || len(raw) != protocol.MaxCandidateBytes {
				t.Fatal("size", len(raw), err)
			}
			o, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = f.n.PreExecuteNormal(t.Context(), &o, 0, &q)
			elapsed := time.Since(start)
			var admission *execution.TransactionError
			if !errors.As(err, &admission) || admission.Index != bad || !errors.Is(err, core.ErrNonceTooHigh) {
				t.Fatal("wrong admission", err)
			}
			start = time.Now()
			f.block(attributedOffer(f, raw, common.Hash{1}))
			imported := time.Since(start)
			step := f.steps[len(f.steps)-1]
			r, err := protocol.DecodeRecord(step.Record)
			if err != nil || r.Decision.Predicate != 6 || parent.ExecutionRoot != f.n.head.ExecutionRoot || parent.E != f.n.head.E {
				t.Fatal("failed prefix changed EL", err)
			}
			full := checkPenaltyCarrier(t, f, step)
			if !bytes.Equal(full.OriginalInput, raw) || full.BuildContext().PublicationPlan == f.n.source.parentRoot {
				t.Fatal("maximum penalty lost original bytes or UPDATE")
			}
			bundle, err := f.n.ExportBundle(f.n.Head().H)
			if err != nil {
				t.Fatal(err)
			}
			bundle.Record = nil
			want := cursor
			want.Head = f.n.Head()
			proof, opening, err := f.n.History().AdvanceProvenArchiveCursor(t.Context(), cursor, &full, bundle)
			if err != nil || opening != nil || proof != want || f.n.CurrentArchiveCursor() != want {
				t.Fatal("transaction penalty changed Published, Applied or L1Origin", err)
			}
			bundle.Source = nil
			if _, _, err := f.n.History().AdvanceProvenArchiveCursor(t.Context(), cursor, &full, bundle); err == nil {
				t.Fatal("unverified UPDATE history")
			}
			data, err := json.Marshal(struct {
				Parent, Head    protocol.Head
				Domain          common.Hash
				Price           uint64
				Record, Witness hexutil.Bytes
			}{parent, f.n.Head(), f.n.frozen.OutboxDomain, f.n.daPrice(), step.Record, step.Witness})
			if err != nil {
				t.Fatal(err)
			}
			checkVector(t, "METIS_EXECUTION_VECTOR_EXPORT", "execution-parameters", "admission-"+strconv.Itoa(bad)+".json.gz", data)
			t.Logf("failure=%d bytes=%d witness=%d admission=%s produceVerifyImport=%s", bad, len(raw), len(step.Witness), elapsed, imported)
		})
	}
}
