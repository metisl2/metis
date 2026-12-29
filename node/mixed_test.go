package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/pk910/dynamic-ssz/sszutils"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

func openReadOnlyExecution(t *testing.T, dir string, img *genesis.Image) *Node {
	t.Helper()
	n, err := new(Coordinator).openNode(t.Context(), dir, img, true)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// groupedTransactions uses the same four independently priced transactions as
// the capacity workload, with deterministic incompressible calldata for Zstd.
func groupedTransactions(t *testing.T, n *Node, s *rolesigner.Signer, nonce uint64, size int) [][]byte {
	t.Helper()
	rng := rand.NewChaCha8([32]byte{42, byte(n.head.H)})
	to := common.Address{0x42}
	rules := n.config.Rules(new(big.Int).SetUint64(n.head.E+1), true, n.head.Time+1)
	var txs [][]byte
	for j := range uint64(4) {
		data := make([]byte, size/4)
		_, _ = rng.Read(data)
		gas, err := core.FloorDataGas(rules, fixtureAddress(s), &to, common.U2560, data, nil)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := types.SignNewTx(fixtureFor(s).key, types.LatestSigner(n.config), &types.DynamicFeeTx{ChainID: n.config.ChainID, Nonce: nonce + j, Gas: gas, GasFeeCap: big.NewInt(2000000000), GasTipCap: big.NewInt(1), To: &to, Data: data})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		txs = append(txs, raw)
	}
	return txs
}

func TestMixedHistory(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	rootDir := t.TempDir()
	crashStage := os.Getenv("METIS_MIXED_CRASH_STAGE")
	if crashStage != "" {
		rootDir = os.Getenv("METIS_MIXED_CRASH_DIR")
	}
	n := installed(t, rootDir, img)
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	replica := installed(t, t.TempDir(), img)
	defer func() {
		if err := replica.Close(); err != nil {
			t.Error(err)
		}
	}()
	signerDir := os.Getenv("METIS_MIXED_SIGNER_DIR")
	if signerDir == "" {
		signerDir = t.TempDir()
	}
	val := validatorSigner(t, signerDir, 1)
	s1 := sequencerSigner(t, t.TempDir(), 2)
	s2 := sequencerSigner(t, t.TempDir(), 3)
	for _, s := range []*rolesigner.Signer{val, s1, s2} {
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	sourceFile := os.Getenv("METIS_SOURCE_HISTORY")
	var history, nextHistory l1source.History
	if sourceFile != "" {
		var err error
		history, err = jsonfile.Read[l1source.History](sourceFile)
		if err != nil {
			t.Fatal(err)
		}
		nextHistory, err = jsonfile.Read[l1source.History](filepath.Join(filepath.Dir(sourceFile), "2.history.json"))
		if err != nil {
			t.Fatal(err)
		}
		if os.Getenv("METIS_REBUILD_GENESIS_FIXTURES") == "1" {
			anchor := img.Anchor()
			facts := l1source.ArchivedFacts{anchor.Finality: anchor}
			for _, input := range []l1source.History{history, nextHistory} {
				anchor, err = input.Successor(img.SourceAuthority(), anchor)
				if err != nil {
					t.Fatal(err)
				}
				facts[anchor.Finality] = anchor
			}
			fixtureFor(val).source, fixtureFor(s1).source, fixtureFor(s2).source = facts, facts, facts
		}
		stageSourceFixture(t, n, replica, &history)
	}
	clock := testClock(n.head.Time)
	feeHistory := sourceFile != "" || os.Getenv("METIS_MIXED_FEE_FIXTURE") == "1"
	offer := func(i, amount uint64) consensus.Offer {
		s := s1
		if i == 1 {
			s = s2
		}
		input := protocol.Quote{BidGwei: amount}
		if feeHistory && (n.head.H == 0 || n.head.H == 3) {
			input.Transactions = [][]byte{originReader(t, n, s2, n.head.E)}
			if n.head.H == 3 && os.Getenv("METIS_INDEXED_HISTORY") != "" {
				input.Transactions = append(input.Transactions, groupedTransactions(t, n, s2, n.head.E+1, 840000)...)
			}
		}
		return consensus.Offer{Index: i, Signer: s, Input: input}
	}
	produce := func(kind protocol.CommitResult, winner uint64, offers ...consensus.Offer) *protocol.Record {
		t.Helper()
		parent := n.Head()
		priorCustody := n.native.Custody
		priorBond := n.native.Members[winner].ActiveGwei
		data, err := n.ProduceBlock(t.Context(), &clock, val, Production{Offers: offers})
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(data)
		if err != nil {
			t.Fatal(err)
		}
		if r.Header.Kind != uint8(kind) || r.Winner.Bid.SequencerIndex != winner {
			t.Fatalf("unexpected decision: %d, %d", r.Header.Kind, r.Winner.Bid.SequencerIndex)
		}
		if crashStage != "" && strconv.FormatUint(r.Header.Height, 10) == os.Getenv("METIS_MIXED_CRASH_HEIGHT") {
			// Exercise the whole CL-only import, including trie and code access,
			// against a physically read-only EL database.
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			n = openReadOnlyExecution(t, rootDir, img)
			n.afterSync = func(stage string) {
				if stage == crashStage {
					os.Exit(73)
				}
			}
		}
		if err = n.Import(t.Context(), data); err != nil {
			t.Fatal(err)
		}
		if sourceFile != "" {
			want := img.Anchor()
			if n.head.H >= 4 {
				want, err = history.Successor(img.SourceAuthority(), want)
				if err != nil {
					t.Fatal(err)
				}
			}
			checkOriginReader(t, n, s2, n.head.E-1, want)
			published := history.Evidence.Header.Hash()
			if n.head.H >= 4 {
				published = nextHistory.Evidence.Header.Hash()
			}
			if n.source.parent.Execution != published {
				t.Fatal("lost published source")
			}
		}
		raw, w, err := n.Export(n.head.H)
		if err != nil {
			t.Fatal(err)
		}
		if r.Header.Height == 1 {
			checkFrozenAuction(t, replica, r)
		}
		switch kind {
		case protocol.NoReveal:
			want := priorCustody
			want.BidBalanceGwei -= 100
			want.PendingPenaltyGwei += 100
			if n.native.Custody != want || n.native.Members[winner].ActiveGwei != priorBond {
				t.Fatal("absence must charge only the winning bid")
			}
			checkRecoveredAbsence(t, replica, r)
			advanced := *r
			advanced.Header.ExecutionHash[0] ^= 1
			advanced.Signature = auctionTestSignature(t, val, protocol.ResultSigning, &advanced.Header)
			wire, err := advanced.MarshalSSZ()
			if err != nil {
				t.Fatal(err)
			}
			material, err := protocol.DecodeSignedRecord(wire)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := replica.verifyAuctionWitness(t.Context(), &material, w, nil, nil); err == nil || err.Error() != "result header differs from replay" {
				t.Fatalf("signed NO_REVEAL with changed execution anchor: %v", err)
			}
		case protocol.InvalidPayload:
			wantCustody := priorCustody
			wantCustody.BondGwei -= 105
			wantCustody.BidBalanceGwei -= 15
			wantCustody.PendingPenaltyGwei += 120
			member := n.native.Members[winner]
			if n.native.Custody != wantCustody || member.ActiveGwei != priorBond-105 || !member.SlashRestricted {
				t.Fatal("incorrect slash accounting or restriction")
			}
			wrongKind := *r
			wrongKind.Header.Kind = uint8(protocol.Normal)
			if _, _, _, err := replica.round().Evaluate(t.Context(), &wrongKind); err == nil || err.Error() != "signed candidate violates registered predicate" {
				t.Fatalf("invalid candidate claimed normal: %v", err)
			}
			bad := *r
			bad.OriginalInput = bytes.Clone(r.OriginalInput)
			bad.OriginalInput[0] ^= 1
			if _, _, _, err := replica.round().Evaluate(t.Context(), &bad); err == nil || err.Error() != "unattributable reveal bytes" {
				t.Fatalf("uncommitted reveal: %v", err)
			}
			if r.Decision.Predicate == consensus.InvalidExecutionHash {
				candidateHash := checkExecutionMismatch(t, replica, r, raw, w)
				for _, prefix := range []string{"metis/requests/", "metis/da-price/"} {
					if found, err := n.cl.Has(append([]byte(prefix), candidateHash[:]...)); err != nil || found {
						t.Fatalf("rejected candidate archived under %s: %v, %v", prefix, found, err)
					}
				}
			}
		case protocol.Normal:
			wrongKind := *r
			wrongKind.Header.Kind = uint8(protocol.InvalidPayload)
			if _, _, _, err := replica.round().Evaluate(t.Context(), &wrongKind); err == nil || err.Error() != "valid candidate claimed invalid" {
				t.Fatalf("valid candidate claimed invalid: %v", err)
			}
		}
		want, err := replica.VerifyWitness(t.Context(), raw, w)
		if err != nil {
			t.Fatalf("witness at %d: %v", n.head.H, err)
		}
		if err = replica.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		if err = replica.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		if want != n.head || want != replica.head {
			t.Fatal("different successor")
		}
		if kind != protocol.Normal && (want.E != parent.E || want.ExecutionHash != parent.ExecutionHash || want.ExecutionRoot != parent.ExecutionRoot) {
			t.Fatal("changed EL on CL-only result")
		}
		if path := os.Getenv("METIS_MIXED_HISTORY"); path != "" {
			base := filepath.Join(path, strconv.FormatUint(want.H, 10))
			if kind == protocol.Normal {
				header, err := rlp.EncodeToBytes(n.CurrentHeader())
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(base+".header.rlp", header, 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(base+".bal.rlp", rawdb.ReadAccessListRLP(n.el, n.head.ExecutionHash, n.head.E), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err = os.WriteFile(base+".ssz", raw, 0600); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(base+".witness.rlp", w, 0600); err != nil {
				t.Fatal(err)
			}
			head, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(path, "head.json"), head, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return r
	}
	if _, err := n.ProduceBlock(t.Context(), &clock, val, Production{}); !errors.Is(err, rolesigner.ErrAttemptClosed) || n.head.H != 0 {
		t.Fatal("empty attempt", err)
	}
	// Keep the first operator as the payer for the H3 slash boundary independently of the parent tie hash.
	competing := uint64(79)
	r := produce(protocol.Normal, 0, offer(1, competing), offer(0, 40), offer(0, 80), offer(0, 900), offer(0, 10))
	if r.Open.Attempt != 2 || r.Winner.Bid.Amount != 80 || r.Winner.Bid.SequencerIndex != 0 || n.native.Members[1].ActiveGwei != 21000 {
		t.Fatal("incorrect frozen bid set")
	}
	if sourceFile != "" {
		for _, node := range []*Node{n, replica} {
			if err := node.StageHistory(&nextHistory); err != nil {
				t.Fatal(err)
			}
		}
	}
	outage := errors.New("delivery service offline")
	interrupted := offer(1, 100)
	interrupted.Deliver = func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{}, outage
	}
	prior := n.Head()
	if _, err := n.ProduceBlock(t.Context(), &clock, val, Production{Offers: []consensus.Offer{interrupted}}); !errors.Is(err, outage) || n.Head() != prior {
		t.Fatalf("delivery outage: %v, head %+v", err, n.Head())
	}
	clock += 10
	silent := offer(1, 100)
	silent.Deliver = func(ctx context.Context, _ protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
		if d.RecoveryRound != 1 {
			t.Fatal("missing recovery round")
		}
		return consensus.Delivery{WindowClosed: true}, clock.WaitUntil(ctx, d.Notice.Notice.RevealDeadline)
	}
	r = produce(protocol.NoReveal, 1, silent)
	old := protocol.AuctionRecord{Record: *r, SelectionSignature: auctionTestSignature(t, val, protocol.SelectionSigning, &r.Selection)}
	old.Decision.DecisionWindowStart = old.Selection.SignedTime
	if err := n.auction().AcceptWindow(s2, &old); !errors.Is(err, consensus.ErrSupersededDelivery) {
		t.Fatalf("superseded recovery round: %v", err)
	}
	if n.native.Members[1].JailUntil != r.Header.Time+n.native.JailSeconds || n.native.Members[1].ActiveGwei != 21000 {
		t.Fatal("incorrect jail transition")
	}
	invalid := func(index uint64, malformed bool) consensus.Offer {
		s := s1
		if index == 1 {
			s = s2
		}
		var raw []byte
		return consensus.Offer{Index: index, Submit: func(_ context.Context, o protocol.Open, _ protocol.NativeSignature) (protocol.SignedBid, error) {
			const quote = 15
			if malformed {
				raw = bytes.Repeat([]byte{0xff}, protocol.MinCandidateBytes)
			} else {
				// At 64 gas per calldata byte the block gas ceiling binds before
				// the SSZ ceiling. Fill four ordinary transactions up to that floor.
				recipient := common.Address{0x42}
				from := fixtureAddress(s2)
				rules := n.config.Rules(new(big.Int).SetUint64(n.head.E+1), true, o.ExecutionTime)
				base, err := core.FloorDataGas(rules, from, &recipient, common.U2560, nil, nil)
				if err != nil {
					return protocol.SignedBid{}, err
				}
				const txCount = 4
				budget := n.CurrentHeader().GasLimit / txCount
				data := make([]byte, (budget-base)/(params.TxTokenPerNonZeroByte*params.TxCostFloorPerToken7976))
				input := protocol.Quote{BidGwei: quote}
				var readerNonces uint64
				if feeHistory {
					readerNonces = n.head.E
					if os.Getenv("METIS_INDEXED_HISTORY") != "" {
						readerNonces += 4
					}
				}
				for nonce := range uint64(txCount) {
					tx, err := types.SignNewTx(fixtureFor(s2).key, types.LatestSigner(n.config), &types.DynamicFeeTx{ChainID: n.config.ChainID, Nonce: nonce + readerNonces, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2000000000), Gas: budget, To: &recipient, Data: data})
					if err != nil {
						return protocol.SignedBid{}, err
					}
					txBytes, err := tx.MarshalBinary()
					if err != nil {
						return protocol.SignedBid{}, err
					}
					input.Transactions = append(input.Transactions, txBytes)
				}
				raw, err = protocol.MarshalSSZ(&input.CandidateInput)
				if err != nil {
					return protocol.SignedBid{}, err
				}
			}
			d := protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw)
			id, err := o.AuctionID()
			if err != nil {
				return protocol.SignedBid{}, err
			}
			b := protocol.Bid{SequencerKeyID: n.native.Members[index].Key.KeyID, AuctionID: id, SequencerIndex: index, Amount: quote, Payload: protocol.PayloadCommitment(protocol.Hash(id), d, nil), ExecutionHash: common.Hash{}}
			plan, err := n.PublicPlan(o.PublicationPlan)
			if err != nil {
				return protocol.SignedBid{}, err
			}
			sig, err := s.SignBid(t.Context(), &o, plan, &b, raw, &clock)
			return protocol.SignedBid{Bid: b, Signature: sig, Descriptor: d}, err
		}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{OriginalInput: raw}, nil
		}}
	}
	r = produce(protocol.InvalidPayload, 0, invalid(0, true))
	if err := protocol.UnmarshalSSZ(new(protocol.CandidateInput), r.OriginalInput); !errors.Is(err, sszutils.ErrOffset) || uint64(len(r.OriginalInput)) != r.Open.MaxCandidateBytes {
		t.Fatalf("maximum-size malformed candidate: length %d, error %v", len(r.OriginalInput), err)
	}
	if r.Decision.Predicate != consensus.InvalidCandidateSSZ || n.native.Custody.PendingPenaltyGwei != 220 || !n.native.Members[0].SlashRestricted {
		t.Fatal("incorrect SSZ penalty")
	}
	clock = testClock(n.native.Members[1].JailUntil - consensus.BidWindowSeconds)
	jailedOpen, err := n.open(clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.PreExecuteNormal(t.Context(), &jailedOpen, 1, &protocol.Quote{BidGwei: 5}); err == nil || err.Error() != "sequencer jailed at open" {
		t.Fatalf("before jail expiry: %v", err)
	}
	lastJailed, err := n.open(n.native.Members[1].JailUntil-1, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = n.PreExecuteNormal(t.Context(), &lastJailed, 1, &protocol.Quote{BidGwei: 5}); err == nil || err.Error() != "sequencer jailed at open" {
		t.Fatalf("last jailed second: %v", err)
	}
	if members, err := n.native.Eligible(clock.Now()); err != nil || len(members) != 0 {
		t.Fatal("jailed sequencer eligible", err)
	}
	clock = testClock(n.native.Members[1].JailUntil)
	treasury := func() uint64 {
		db, err := elstate.New(n.head.ExecutionRoot, n.db)
		if err != nil {
			t.Fatal(err)
		}
		return db.GetBalance(n.frozen.Treasury).Uint64()
	}
	before := treasury()
	parent := n.head
	r = produce(protocol.Normal, 1, offer(1, 50))
	if r.Open.OpenTime != n.native.Members[1].JailUntil {
		t.Fatal("jail equality boundary")
	}
	var gasCharged uint64
	for _, receipt := range rawdb.ReadReceipts(n.el, n.head.ExecutionHash, n.head.E, n.CurrentHeader().Time, n.config) {
		gasCharged += receipt.GasUsed
	}
	if n.native.Custody.PendingPenaltyGwei != 0 || treasury()-before != 220*params.GWei+gasCharged*n.CurrentHeader().BaseFee.Uint64() || *n.CurrentHeader().ParentBeaconRoot != parent.BlockID {
		t.Fatalf("pending penalty %d, treasury delta %d, charged gas %d, base fee %s", n.native.Custody.PendingPenaltyGwei, treasury()-before, gasCharged, n.CurrentHeader().BaseFee)
	}
	r = produce(protocol.InvalidPayload, 1, invalid(1, false))
	if r.Decision.Predicate != consensus.InvalidExecutionHash || n.native.Custody.PendingPenaltyGwei != 120 {
		t.Fatal("incorrect execution hash penalty")
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(rootDir, img)
	if err != nil {
		t.Fatal(err)
	}
	if n.Head() != replica.Head() {
		t.Fatal("restart lost final common head")
	}
}

func checkRecoveredAbsence(t *testing.T, replica *Node, r *protocol.Record) {
	t.Helper()
	start := r.Decision.DecisionWindowStart
	end, err := protocol.DecisionDeadline(r.Open, r.Selection, start)
	if err != nil || start <= r.Selection.RevealDeadline+protocol.NoticeLeadSeconds || r.Header.Time != end {
		t.Fatal("absence judgment did not close the replacement window at its deadline", err)
	}
	for _, tc := range []struct {
		at   uint64
		want string
	}{
		{start - 1, "result before authorized window"},
		{end - 1, "missing timely delivery judgment"},
	} {
		early := *r
		early.Header.Time = tc.at
		if _, _, _, err := replica.round().Evaluate(t.Context(), &early); err == nil || err.Error() != tc.want {
			t.Fatalf("absence at %d: got %v, want %s", tc.at, err, tc.want)
		}
	}
	inputs, err := r.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	signatures := r.RawSignatures()
	signatures[0], signatures[1] = signatures[1], signatures[0]
	swapped, err := inputs.WithWitnesses(signatures, r.SignerKeys, r.KeyRevealWitnesses)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = replica.round().Evaluate(t.Context(), swapped); !errors.Is(err, protocol.ErrInvalidSignatureValues) {
		t.Fatalf("swapped winning Bid and Result signatures: %v", err)
	}
	for _, start := range []uint64{r.Selection.SignedTime - 1, r.Selection.SignedTime + 1, r.Selection.RevealDeadline + protocol.NoticeLeadSeconds} {
		forged := *r
		forged.Decision.DecisionWindowStart = start
		if _, _, _, err := replica.round().Evaluate(t.Context(), &forged); err == nil || err.Error() != "invalid recovery window" {
			t.Fatalf("illegal window %d: %v", start, err)
		}
	}

}

func checkExecutionMismatch(t *testing.T, replica *Node, r *protocol.Record, raw, w []byte) common.Hash {
	t.Helper()
	var input protocol.CandidateInput
	if err := protocol.UnmarshalSSZ(&input, r.OriginalInput); err != nil {
		t.Fatal(err)
	}
	candidate, err := replica.PreExecuteNormal(t.Context(), &r.Open, r.Winner.Bid.SequencerIndex, &protocol.Quote{BidGwei: r.Winner.Bid.Amount, CandidateInput: input}, r.KeyRevealWitnesses...)
	if err != nil {
		t.Fatal(err)
	}
	block := candidate.Execution.Block
	if block.Hash() == r.Winner.Bid.ExecutionHash || len(block.Transactions()) != 4 {
		t.Fatal("expected an executable four-transaction candidate with a mismatching hash")
	}
	if path := os.Getenv("METIS_MIXED_HISTORY"); path != "" {
		header, err := rlp.EncodeToBytes(block.Header())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, strconv.FormatUint(r.Header.Height, 10)+".candidate-header.rlp"), header, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var missing consensus.Witness
	if err := rlp.DecodeBytes(w, &missing); err != nil {
		t.Fatal(err)
	}
	clear(missing.EL.State)
	truncated, err := rlp.EncodeToBytes(&missing)
	if err != nil {
		t.Fatal(err)
	}
	var absent *trie.MissingNodeError
	if _, err := replica.VerifyWitness(t.Context(), raw, truncated); !errors.As(err, &absent) {
		t.Fatalf("missing candidate EL state: %v", err)
	}
	return block.Hash()
}

func checkFrozenAuction(t *testing.T, replica *Node, record *protocol.Record) {
	t.Helper()
	parent := replica.Head()
	for _, tc := range []struct {
		name, reason string
		edit         func(*protocol.Record)
	}{
		{"wrong selected bid", "selection differs from winner or deadline", func(r *protocol.Record) { r.Selection.WinningBid[0] ^= 1 }},
		{"incomplete descriptor", "invalid candidate descriptor", func(r *protocol.Record) { r.Winner.Descriptor.OriginalByteLength = 0 }},
		{"wrong bid signer", protocol.BidSigning.String() + ": invalid signature values", func(r *protocol.Record) {
			r.Winner.Signature = bytes.Clone(r.Winner.Signature)
			r.Winner.Signature[64] ^= 1
		}},
	} {
		r := *record
		tc.edit(&r)
		raw, err := protocol.MarshalSSZ(&r)
		if err != nil {
			t.Fatal(err)
		}
		if err := replica.Import(t.Context(), raw); err == nil || err.Error() != tc.reason || replica.Head() != parent {
			t.Fatalf("%s: got %v, head %v", tc.name, err, replica.Head())
		}
	}
}
