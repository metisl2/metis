package node

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/jsonfile"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

func TestCandidateReceiptKeyControl(t *testing.T) {
	b := protocol.SignedBid{Signature: make([]byte, 59)}
	sample.Begin("control-map")
	seen := map[rolesigner.BidReceiptKey]bool{rolesigner.ReceiptKey(b): true}
	sample.End()
	b.Signature[0]++
	if seen[rolesigner.ReceiptKey(b)] || !seen[rolesigner.ReceiptKey(protocol.SignedBid{Signature: make([]byte, 59)})] {
		t.Fatal("receipt key changed with the bid")
	}
}

func measureCandidate(t testing.TB, id string, op func() error) error {
	b, bench := t.(*testing.B)
	if bench {
		b.StartTimer()
	}
	sample.Begin(id)
	err := op()
	sample.End()
	if bench {
		b.StopTimer()
	}
	return err
}

func candidateBenchmarks(b *testing.B, cases []string, run func(testing.TB, string)) {
	for _, id := range cases {
		b.Run(id, func(b *testing.B) {
			b.StopTimer()
			for range b.N {
				run(b, id)
			}
		})
	}
}

func transferEnvelope(t testing.TB, n *Node, seed byte, nonce uint64) []byte {
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{seed}, 32))
	sample.Check(t, err)
	to := common.HexToAddress("0xb001")
	tx, err := types.SignNewTx(key, types.LatestSigner(n.config), &types.DynamicFeeTx{ChainID: n.config.ChainID, Nonce: nonce, GasFeeCap: big.NewInt(2_000_000_000), GasTipCap: big.NewInt(1), Gas: 50000, To: &to})
	sample.Check(t, err)
	data, err := tx.MarshalBinary()
	sample.Check(t, err)
	return data
}

func candidateBundle(t testing.TB) storage.ReplayBundle {
	data := sample.Input(t, "normal.bundle", func() []byte {
		n := installed(t, t.TempDir(), testgenesis.Approved(t))
		v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, t.TempDir(), 2)
		defer func() { sample.Check(t, errors.Join(n.Close(), v.Close(), s.Close())) }()
		clock := testClock(n.Head().Time + 1)
		raw, err := n.Produce(t.Context(), &clock, v, s, workload(t, n))
		sample.Check(t, err)
		sample.Check(t, n.Import(t.Context(), raw))
		bundle, err := n.ExportBundle(1)
		sample.Check(t, err)
		out, err := json.Marshal(bundle)
		sample.Check(t, err)
		return out
	})
	var bundle storage.ReplayBundle
	sample.Check(t, json.Unmarshal(data, &bundle))
	return bundle
}

// Generate this alternative once, using the same development Validator and
// the Result signing domain. An alternative Bid would leave the receipt equal.
func alternativeResult(t testing.TB, raw []byte) []byte {
	r, err := protocol.DecodeRecord(raw)
	sample.Check(t, err)
	alternate := sample.Input(t, "alternative.ssz", func() []byte {
		copy := *r
		key, e := mldsa.NewPrivateKey(mldsa.MLDSA65(), common.LeftPadBytes([]byte{1}, 32))
		sample.Check(t, e)
		digest, e := protocol.SigningDigest(protocol.ResultSigning, &r.Header)
		sample.Check(t, e)
		copy.Signature, e = key.Sign(rand.Reader, digest[:], nil)
		sample.Check(t, e)
		result, e := copy.MarshalSSZ()
		sample.Check(t, e)
		return result
	})
	other, err := protocol.DecodeRecord(alternate)
	sample.Check(t, err)
	if r.Header != other.Header || bytes.Equal(r.Signature, other.Signature) {
		t.Fatal("missing alternative Result")
	}
	for _, record := range []*protocol.Record{r, other} {
		sample.Check(t, protocol.VerifySignature(protocol.ImplementedAlgorithms(), protocol.ResultSigning, &record.Header, record.Signature, record.SignerKeys[1]))
	}
	return alternate
}

var importCases = []string{"signed", "bundle", "published", "origin", "queue", "wal", "alternate", "wal-restart", "cold", "request", "signature", "receipt-error"}

func candidateImport(t testing.TB, id, seed string) {
	b := candidateBundle(t)
	img := testgenesis.Approved(t)
	dir := t.TempDir()
	if seed == "" {
		sample.Check(t, img.Install(dir))
	} else {
		sample.Check(t, os.CopyFS(dir, os.DirFS(seed)))
	}
	n, openErr := OpenNode(dir, img)
	sample.Check(t, openErr)
	defer func() {
		if n != nil {
			sample.Check(t, n.Close())
		}
	}()
	parent := n.Head()
	saved := b.Record
	r, err := protocol.DecodeRecord(saved)
	sample.Check(t, err)
	f, err := r.NativeReplay()
	sample.Check(t, err)
	if id == "wal" || id == "alternate" || id == "wal-restart" {
		verified, e := n.round().VerifyStored(t.Context(), r, f)
		sample.Check(t, e)
		sample.Check(t, n.prepareRecord(saved, r.Open.PublicationPlan, verified.Head.ExecutionRoot))
		if id == "alternate" {
			b.Record = alternativeResult(t, saved)
		}
	}
	if id == "signature" || id == "bid-signature" || id == "bid-opening" {
		bad := *r
		switch id {
		case "signature":
			bad.Signature = bytes.Clone(r.Signature)
			bad.Signature[0] ^= 1
		case "bid-opening":
			bad.OriginalInput = bytes.Clone(r.OriginalInput)
			bad.OriginalInput[0] ^= 1
		case "bid-signature":
			bad.Winner = r.Winner.Clone()
			bad.Winner.Signature[0] ^= 1
		}
		b.Record, err = bad.MarshalSSZ()
		sample.Check(t, err)
	}
	if id == "cold" || id == "wal-restart" {
		if id == "cold" {
			sample.Check(t, n.Import(t.Context(), saved))
		}
		sample.Check(t, n.Close())
		n = nil
	}
	receiptErr := errors.New("receipt unavailable")
	var receipt, received protocol.SignedHeader
	var origin *execution.OriginInterval
	var queue *execution.QueueInterval
	var reads int
	ctx := t.Context()
	err = measureCandidate(t, id, func() error {
		var e error
		switch id {
		case "cold", "wal-restart":
			n, e = OpenNodeContext(ctx, dir, img)
		case "bundle":
			received, e = n.ReplayBundle(ctx, b, nil, nil)
		case "origin":
			origin, e = n.ReplayOriginTransition(ctx, b)
		case "queue":
			queue, e = n.ReplayQueueTransition(ctx, b)
		case "published":
			e = n.ImportPublishedRecord(ctx, b.Record, f.Public(), func() (*l1source.History, error) { reads++; return nil, nil })
		default:
			received, e = n.ReplaySigned(ctx, storage.SignedReplay{Record: b.Record, Source: b.Source}, func(protocol.ResultHeader) bool { return id != "request" }, nil, nil, func(h protocol.SignedHeader) error {
				receipt = h
				if id == "receipt-error" {
					return receiptErr
				}
				return nil
			})
		}
		return e
	})
	switch id {
	case "origin":
		sample.Check(t, err)
		if origin == nil || origin.Public.Number != n.Head().E || len(origin.Public.Projection) != 0 || origin.Public.PreRoot != origin.Public.PostRoot {
			t.Fatal("first NORMAL must preserve the pre-Origin root")
		}
	case "queue":
		sample.Check(t, err)
		if queue == nil || queue.Number != n.Head().E || queue.PostRoot != n.Head().ExecutionRoot {
			t.Fatal("queue interval differs from the installed execution head")
		}
	case "signature", "bid-signature":
		sample.Rejection(t, id, err, protocol.ErrInvalidSignatureValues)
	case "bid-opening":
		sample.RejectionText(t, id, err, "unattributable reveal bytes")
	case "request":
		sample.Rejection(t, id, err, ErrInvalidSignedReplay)
	case "receipt-error":
		sample.Rejection(t, id, err, receiptErr)
	default:
		sample.Check(t, err)
	}
	reject := err != nil
	if n.Halted() || reject && n.Head() != parent {
		t.Fatal(id, n.Head(), err)
	}
	if (id == "published" && reads != 1) || (id != "published" && reads != 0) {
		t.Fatal("history reads", reads)
	}
	var installedWire []byte
	if !reject {
		installedWire, err = storage.ReadSignedRecord(n.cl, 1)
		sample.Check(t, err)
		if !bytes.Equal(installedWire, saved) || n.Head().ConsensusRoot != r.Header.ConsensusRoot || n.Head().ExecutionHash != r.Header.ExecutionHash {
			t.Fatal("wrong installed representation", id)
		}
		if received.Header.Height != 0 {
			got, e := protocol.DecodeRecord(b.Record)
			sample.Check(t, e)
			if !bytes.Equal(received.Signature, got.Signature) || id != "bundle" && !bytes.Equal(receipt.Signature, got.Signature) {
				t.Fatal("wrong incoming receipt")
			}
		}
	}
	pending, e := storage.PendingRecord(n.cl)
	sample.Check(t, e)
	if pending != nil {
		t.Fatal("unexpected WAL")
	}
	sample.Save(t, id, []any{received, receipt, installedWire, n.Head(), reject, n.Halted()})
}

// A valid Result signature does not authenticate the detached Bid signature.
// The trace also checks that this rejection never opens the candidate.
func TestCandidateBidRejection(t *testing.T) {
	candidateImport(t, "bid-signature", "")
	candidateImport(t, "bid-opening", "")
}

func TestCandidateImportTrace(t *testing.T) {
	for _, id := range importCases {
		if id == "origin" || id == "queue" {
			continue
		}
		t.Run(id, func(t *testing.T) { candidateImport(t, id, "") })
	}
}

func TestIntervalDecodeScopes(t *testing.T) {
	for _, id := range []string{"origin", "queue"} {
		t.Run(id, func(t *testing.T) { candidateImport(t, id, "") })
	}
}

func TestIntervalKeyReveals(t *testing.T) {
	t.Parallel()
	const path = "../spec/testvectors/requests/TestConsecutiveKeyRotations.json"
	history, err := jsonfile.Read[struct{ Steps []requestStep }](path)
	sample.Check(t, err)
	if len(history.Steps) < 2 {
		t.Fatal("missing H2 key rotations")
	}
	step := history.Steps[1]
	record, err := protocol.DecodeRecord(step.Record)
	sample.Check(t, err)
	var header types.Header
	sample.Check(t, rlp.DecodeBytes(step.Header, &header))
	if header.Hash() != record.Header.ExecutionHash || len(record.KeyRevealWitnesses) != 2 {
		t.Fatal("expected the signed H2 execution header and two reveal witnesses")
	}

	// Each interval installs H2, so start both replays at the same signed H1.
	ctx := t.Context()
	img := testgenesis.Approved(t)
	parent := func() *Node {
		n := installed(t, t.TempDir(), img)
		t.Cleanup(func() { sample.Check(t, n.Close()) })
		sample.Check(t, n.Import(ctx, history.Steps[0].Record))
		return n
	}
	a, b := parent(), parent()
	bundle := storage.ReplayBundle{Record: step.Record, Witness: step.Witness}
	origin, err := a.ReplayOriginTransition(ctx, bundle)
	sample.Check(t, err)
	queue, err := b.ReplayQueueTransition(ctx, bundle)
	sample.Check(t, err)
	// This block has two user transactions and no intervening withdrawals.
	prefix, err := a.InstalledView().TransactionPrefixWitness(ctx, &header, 2)
	sample.Check(t, err)
	if origin.Public.PostRoot != prefix.Public.PreRoot || prefix.Public.PostRoot != queue.PreRoot {
		t.Fatal("Origin, transaction and Queue intervals do not join at H2")
	}
	if queue.PostRoot != header.Root || b.Head().ExecutionRoot != header.Root || a.Head() != b.Head() {
		t.Fatalf("H2 Queue root %s, installed %s, signed %s", queue.PostRoot, b.Head().ExecutionRoot, header.Root)
	}
}

func BenchmarkCandidateImport(b *testing.B) {
	seed := b.TempDir()
	sample.Check(b, testgenesis.Approved(b).Install(seed))
	candidateBenchmarks(b, importCases, func(t testing.TB, id string) { candidateImport(t, id, seed) })
	candidateBenchmarks(b, []string{"penalty"}, candidateRepair)
}

func candidateRepair(t testing.TB, id string) {
	root := os.Getenv("METIS_REOPEN_FIXTURE")
	if root == "" {
		t.Skip("requires closed penalty deployment")
	}
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(root, "both.json"))
	img := testgenesis.ApprovedFrom(t, filepath.Join(root, "source"))
	path := filepath.Join(t.TempDir(), "both")
	sample.Check(t, os.CopyFS(path, os.DirFS(filepath.Join(root, "both"))))
	n, err := OpenNodeContext(t.Context(), path, img)
	sample.Check(t, err)
	read := func(name string) []byte {
		raw, e := os.ReadFile(filepath.Join(root, "history", "3."+name))
		sample.Check(t, e)
		return raw
	}
	bundle := storage.ReplayBundle{Record: read("ssz"), Witness: read("witness.rlp")}
	err = measureCandidate(t, id, func() error { return n.RestoreCandidate(t.Context(), 3, bundle) })
	sample.Check(t, n.Close())
	sample.Check(t, err)
	n, err = OpenNodeContext(t.Context(), path, img)
	sample.Check(t, err)
	defer func() {
		if n != nil {
			sample.Check(t, n.Close())
		}
	}()
	row, err := n.Records().InstalledReplay(3)
	sample.Check(t, err)
	full, err := row.RequireNative()
	sample.Check(t, err)
	r, err := protocol.DecodeRecord(bundle.Record)
	sample.Check(t, err)
	if !full.Matches(r) {
		t.Fatal("repaired opening differs")
	}
	sample.Save(t, id, []any{n.Head(), row.Public().RecordHash(), n.Halted()})
}
func TestCandidateRepairTrace(t *testing.T) { candidateRepair(t, "penalty") }

func TestSignedHeaderIsolation(t *testing.T) {
	b := candidateBundle(t)
	for _, id := range []string{"next", "overlap", "observed", "alternate", "paused", "reopened"} {
		t.Run(id, func(t *testing.T) {
			img := testgenesis.Approved(t)
			dir := t.TempDir()
			n := installed(t, dir, img)
			defer func() {
				if n != nil {
					sample.Check(t, n.Close())
				}
			}()
			r, err := protocol.DecodeRecord(b.Record)
			sample.Check(t, err)
			if id == "paused" || id == "reopened" {
				v := validatorSigner(t, t.TempDir(), 1)
				defer func() { sample.Check(t, v.Close()) }()
				child, cancel := context.WithCancel(t.Context())
				defer cancel()
				v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
					if p == protocol.OpenSigning && stage == "intent" {
						cancel()
					}
				}
				clock := testClock(r.Open.OpenTime + 1)
				_, _, err = n.auction().SignOpen(child, &clock, v, 1)
				if !errors.Is(err, context.Canceled) {
					t.Fatal("reserve Open", err)
				}
				h, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: b.Record, Source: b.Source}, nil, v, nil, nil)
				if !errors.Is(err, storage.ErrConflictingSigningIntent) || n.Halted() || n.observed == nil {
					t.Fatal("must pause", err)
				}
				clear(h.Signature)
				if id == "reopened" {
					sample.Check(t, n.Close())
					n, err = OpenNode(dir, img)
					sample.Check(t, err)
				}
				if !bytes.Equal(n.observed.Signature, r.Signature) {
					t.Fatal("observed signature changed")
				}
				r.Header.ConsensusRoot[0] ^= 1
				other := protocol.SignedHeader{Header: r.Header, Signature: bytes.Clone(r.Signature)}
				if err = n.ObserveNextHeader(other, nil); err == nil || n.Halted() {
					t.Fatal("unauthenticated header", err)
				}
				d, e := protocol.SigningDigest(protocol.ResultSigning, &r.Header)
				sample.Check(t, e)
				other.Signature, err = testkeys.Sign(d[:], fixtureFor(v).key)
				sample.Check(t, err)
				if err = n.ObserveNextHeader(other, nil); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
					t.Fatal("missed authenticated conflict", err)
				}
				return
			}
			if id == "observed" {
				h := protocol.SignedHeader{Header: r.Header, Signature: bytes.Clone(r.Signature)}
				sample.Check(t, n.ObserveNextHeader(h, nil))
				clear(h.Signature)
				if !bytes.Equal(n.observed.Signature, r.Signature) {
					t.Fatal("authenticated header aliases caller")
				}
				return
			}
			raw := b.Record
			if id == "overlap" {
				sample.Check(t, n.Import(t.Context(), raw))
			}
			if id == "alternate" {
				result, e := n.round().Verify(t.Context(), r)
				sample.Check(t, e)
				sample.Check(t, n.prepareRecord(raw, r.Open.PublicationPlan, result.Head.ExecutionRoot))
				raw = alternativeResult(t, raw)
			}
			incoming, err := protocol.DecodeRecord(raw)
			sample.Check(t, err)
			var callback protocol.SignedHeader
			result, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw, Source: b.Source}, nil, nil, nil, func(h protocol.SignedHeader) error {
				if !bytes.Equal(h.Signature, incoming.Signature) {
					t.Fatal("wrong receipt")
				}
				callback = h
				h.Signature[0] ^= 1
				return nil
			})
			sample.Check(t, err)
			if !bytes.Equal(result.Signature, incoming.Signature) {
				t.Error("receipt changed returned header")
			}
			clear(result.Signature)
			if callback.Signature[0] != incoming.Signature[0]^1 {
				t.Error("return changed receipt")
			}
			stored, err := storage.ReadSignedRecord(n.cl, 1)
			sample.Check(t, err)
			if !bytes.Equal(stored, b.Record) {
				t.Error("receipt changed installed sidecar")
			}
			sample.Check(t, n.Close())
			n, err = OpenNode(dir, img)
			sample.Check(t, err)
			stored, err = storage.ReadSignedRecord(n.cl, 1)
			sample.Check(t, err)
			if !bytes.Equal(stored, b.Record) {
				t.Fatal("reopened representation changed")
			}
		})
	}
}

var executionCases = []string{"stored", "conditional", "4096", "4097", "first", "last", "nonce64", "encoding64", "malformed", "count-before-reveal", "reveal-before-tx"}

func candidateExecution(t testing.TB, id string) {
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	defer func() {
		if n != nil {
			sample.Check(t, n.Close())
		}
	}()
	ctx := t.Context()
	if id == "stored" || id == "conditional" {
		b := candidateBundle(t)
		r, e := protocol.DecodeRecord(b.Record)
		sample.Check(t, e)
		f, e := r.NativeReplay()
		sample.Check(t, e)
		var next consensus.Successor
		err := measureCandidate(t, id, func() error {
			if id == "stored" {
				v, e := n.round().VerifyStored(ctx, r, f)
				next = v.Successor
				return e
			}
			var err error
			next, err = n.round().ReplayConditional(ctx, &f)
			return err
		})
		sample.Check(t, err)
		c := next.Execution.Block()
		if len(c.Receipts) != 4 || c.Receipts[3].Status != 0 || next.Head.ExecutionHash != r.Header.ExecutionHash {
			t.Fatal("wrong replay effect")
		}
		sample.Save(t, id, []any{next.Head, c.Receipts, c.ExecutionGas, c.StateGas, c.Outbox, c.ExecutionRequests})
		return
	}
	h := n.CurrentHeader()
	h.GasLimit = 4097 * 50000
	n.native.Execution.TargetGasLimit = h.GasLimit
	sample.Check(t, n.native.RestoreCommitments())
	n.head.ConsensusRoot = common.Hash(n.native.Tree.Root())
	rawdb.WriteHeader(n.el, h)
	n.head.ExecutionHash = h.Hash()
	rawdb.WriteCanonicalHash(n.el, h.Hash(), n.head.E)
	publishSyntheticParent(t, n)
	raw := sample.Input(t, "transfers.ssz", func() []byte {
		c := protocol.CandidateInput{}
		for i := range 4097 {
			c.Transactions = append(c.Transactions, transferEnvelope(t, n, 3, uint64(i)))
		}
		data, e := protocol.MarshalSSZ(&c)
		sample.Check(t, e)
		return data
	})
	var c protocol.CandidateInput
	sample.Check(t, protocol.UnmarshalSSZ(&c, raw))
	c.Transactions = c.Transactions[:4096]
	want := uint8(6)
	switch id {
	case "4096":
		want = 0
	case "4097", "malformed", "count-before-reveal":
		c.Transactions = append(c.Transactions, nil)
		want = 4
		if id == "count-before-reveal" {
			c.KeyReveals = []protocol.KeyRevealCommitment{{}}
		}
	case "first":
		c.Transactions[0] = nil
	case "last":
		c.Transactions[4095] = nil
	case "nonce64":
		c.Transactions[64] = c.Transactions[0]
		c.Transactions[65] = nil
	case "encoding64":
		c.Transactions[64] = []byte{0x77}
	case "reveal-before-tx":
		c.KeyReveals = []protocol.KeyRevealCommitment{{}}
		c.Transactions[0] = nil
		want = 3
	}
	raw, err := protocol.MarshalSSZ(&c)
	sample.Check(t, err)
	if id == "malformed" {
		clear(raw[8+4096*4 : 8+4097*4])
		want = 1
	}
	o, err := n.open(n.Head().Time+1, 1)
	sample.Check(t, err)
	r := protocol.Record{Open: o, OriginalInput: raw}
	r.Winner.Bid.Amount = 1
	r.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw)
	if want == 0 {
		proposal, e := n.round().PreExecuteNormal(ctx, &o, 0, &protocol.Quote{CandidateInput: c, BidGwei: 1})
		sample.Check(t, e)
		r.Winner.Bid.ExecutionHash = proposal.Execution.Block.Hash()
	}
	var got *consensus.CandidateTransition
	var predicate uint8
	err = measureCandidate(t, id, func() error {
		var e error
		got, predicate, e = n.round().CheckCandidate(ctx, &r)
		return e
	})
	sample.Check(t, err)
	if predicate != want {
		t.Fatal(id, predicate, want)
	}
	var results []any
	if want == 0 {
		x := got.Execution
		// Amsterdam charges the base plus the cold recipient for zero-value calls.
		if len(x.Receipts) != 4096 || x.Block.Hash() != r.Winner.Bid.ExecutionHash || x.Receipts[4095].CumulativeGasUsed != 4096*(12_000+3_000) {
			t.Fatal("wrong success", len(x.Receipts), x.Block.Hash(), r.Winner.Bid.ExecutionHash, x.Receipts[0].GasUsed, x.Receipts[len(x.Receipts)-1].CumulativeGasUsed, x.Header.GasUsed)
		}
		results = []any{x.Header.Root, x.Block.Hash(), got.Native.Tree.Root(), x.Header.ReceiptHash, x.Header.GasUsed, x.Outbox, x.ExecutionRequests}
	} else if want == 6 && got.Execution.Witness == nil {
		t.Fatal("no collected witness")
	}
	sample.Save(t, id, []any{n.Head(), predicate, r.Winner.Descriptor, results})
}
func TestCandidateExecutionTrace(t *testing.T) {
	for _, id := range executionCases {
		t.Run(id, func(t *testing.T) { candidateExecution(t, id) })
	}
}
func BenchmarkCandidateExecution(b *testing.B) {
	candidateBenchmarks(b, executionCases, candidateExecution)
}

func TestSelectedRecordOwnership(t *testing.T) {
	b := candidateBundle(t)
	img := testgenesis.Approved(t)
	n := installed(t, t.TempDir(), img)
	defer func() { sample.Check(t, n.Close()) }()
	saved, err := protocol.DecodeRecord(b.Record)
	sample.Check(t, err)
	verified, err := n.round().Verify(t.Context(), saved)
	sample.Check(t, err)
	sample.Check(t, n.prepareRecord(b.Record, saved.Open.PublicationPlan, verified.Head.ExecutionRoot))
	for _, id := range []string{"signature", "sidecar", "opening", "request"} {
		t.Run(id, func(t *testing.T) {
			r, e := protocol.DecodeRecord(alternativeResult(t, b.Record))
			sample.Check(t, e)
			switch id {
			case "signature":
				r.Signature[0] ^= 1
			case "sidecar":
				r.KeyRevealWitnesses = []protocol.KeyRevealSidecar{{}}
			case "opening":
				r.OriginalInput[0] ^= 1
			case "request":
				r.Header.Height++
			}
			raw, e := r.MarshalSSZ()
			sample.Check(t, e)
			e = measureCandidate(t, "selected-"+id, func() error {
				_, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw, Source: b.Source}, func(h protocol.ResultHeader) bool { return h.Height == 1 }, nil, nil, func(protocol.SignedHeader) error { t.Fatal("unexpected receipt"); return nil })
				return err
			})
			switch id {
			case "signature":
				sample.Rejection(t, "selected-"+id, e, protocol.ErrInvalidSignatureValues)
			case "request":
				sample.Rejection(t, "selected-"+id, e, ErrInvalidSignedReplay)
			case "sidecar":
				sample.RejectionText(t, "selected-"+id, e, "signed record contains an incorrect key reveal witness count")
			case "opening":
				sample.RejectionText(t, "selected-"+id, e, "unattributable candidate")
			}
			pending, readErr := storage.PendingRecord(n.cl)
			sample.Check(t, readErr)
			if e == nil || n.Halted() || !bytes.Equal(pending, b.Record) || n.Head().H != 0 {
				t.Fatal("changed pending selection", e)
			}
			sample.Save(t, "selected-"+id, []any{pending, n.Head(), n.Halted()})
		})
	}
	incoming := alternativeResult(t, b.Record)
	h, err := n.ReplayBundle(t.Context(), storage.ReplayBundle{Record: incoming, Witness: b.Witness, Source: b.Source}, nil, nil)
	sample.Check(t, err)
	other, err := protocol.DecodeRecord(incoming)
	sample.Check(t, err)
	if !bytes.Equal(h.Signature, other.Signature) {
		t.Fatal("returned WAL signature")
	}
	clear(h.Signature)
	clear(incoming)
	installed, err := storage.ReadSignedRecord(n.cl, 1)
	sample.Check(t, err)
	if !bytes.Equal(installed, b.Record) {
		t.Fatal("installed alternative")
	}
}
