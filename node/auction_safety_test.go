package node

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

type limitedParentReads struct {
	core.ChainContext
	remaining int
}

func (c *limitedParentReads) CurrentHeader() *types.Header {
	if c.remaining == 0 {
		return nil
	}
	c.remaining--
	return c.ChainContext.CurrentHeader()
}

func TestPreExecuteNormalReusesParent(t *testing.T) {
	t.Parallel()
	f := newRequestNodes(t, testgenesis.Approved(t))
	parent, cursor := f.n.Head(), f.n.native.Ledger.Meta.NextIndex
	f.n.OnExecutionHead = func(uint64, uint64) { t.Error("preview notified subscribers") }
	for _, signer := range []*rolesigner.Signer{f.val, f.seq, f.other} {
		signer.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
			t.Errorf("preview reached %s signing at %s", p, stage)
		}
	}
	open, err := f.n.open(f.clock.Now(), protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	round := f.n.round()
	round.Head.ExecutionRoot[0] ^= 1
	mismatch := open
	mismatch.Parent = round.Head
	if _, err := round.ValidateOpenEnvelope(mismatch); err == nil || err.Error() != "execution parent unavailable" {
		t.Fatal("accepted a mismatched parent state root", err)
	}
	input := protocol.Quote{BidGwei: 1}
	broken := input
	broken.Transactions = [][]byte{{0x01}}
	if next, err := f.n.PreExecuteNormal(t.Context(), &open, 0, &broken); err == nil || next != nil {
		t.Fatal("accepted a truncated transaction", err)
	}
	valid, err := f.n.PreExecuteNormal(t.Context(), &open, 0, &input)
	if err != nil {
		t.Fatal(err)
	}
	// The old path dereferenced a third read after two successful checks.
	for _, reads := range []int{2, 1, 0} {
		round := f.n.round()
		round.Chain = &limitedParentReads{ChainContext: round.Chain, remaining: reads}
		next, err := round.PreExecuteNormal(t.Context(), &open, 0, &input)
		if reads == 0 {
			if err == nil || err.Error() != "execution parent unavailable" || next != nil {
				t.Fatalf("missing execution parent: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%d available parent reads: %v", reads, err)
		}
		if next.Execution.Block.ParentHash() != open.Parent.ExecutionHash || next.Execution.Block.Hash() != valid.Execution.Block.Hash() {
			t.Fatal("candidate did not extend the checked parent deterministically")
		}
	}
	if f.n.Head() != parent || f.n.History().Head() != parent || f.n.native.Ledger.Meta.NextIndex != cursor {
		t.Fatal("pre-execution advanced the installed parent")
	}
}

type unavailableSource struct{ calls int }

func (s *unavailableSource) Confirm(context.Context, l1source.Anchor) error {
	s.calls++
	return errors.New("source unavailable")
}

func TestIndependentBidFailure(t *testing.T) {
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	v := validatorSigner(t, t.TempDir(), 1)
	s1 := sequencerSigner(t, t.TempDir(), 2)
	s2 := sequencerSigner(t, t.TempDir(), 3)
	defer func() {
		if err := errors.Join(n.Close(), v.Close(), s1.Close(), s2.Close()); err != nil {
			t.Error(err)
		}
	}()
	outage := new(unavailableSource)
	fixtureFor(s2).source = outage
	ordinary := consensus.Offer{Index: 0, Signer: s1, Input: protocol.Quote{BidGwei: 20}}
	failed := consensus.Offer{Index: 1, Signer: s2, Input: protocol.Quote{BidGwei: 50}}
	parent := n.Head()
	clock := testClock(parent.Time)
	var invalidChecks int
	invalidRaise := consensus.Offer{Index: 0, Submit: func(ctx context.Context, o protocol.Open, sig protocol.NativeSignature) (protocol.SignedBid, error) {
		r := protocol.AuctionRecord{Open: o, OpenSignature: sig}
		if err := n.auction().SignBid(ctx, &clock, s1, &r, 0, protocol.Quote{BidGwei: 60}); err != nil {
			t.Fatal(err)
		}
		packet := r.Winner
		packet.Signature[64] ^= 1
		if err := n.round().ValidateEntry(&o, r.Winner.Bid.AuctionID, packet); err == nil || err.Error() != protocol.BidSigning.String()+": invalid signature values" {
			t.Fatalf("invalid higher quote: %v", err)
		}
		invalidChecks++
		return packet, nil
	}}
	if raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{failed, invalidRaise}}); !errors.Is(err, rolesigner.ErrAttemptClosed) || len(raw) != 0 || n.Head() != parent || outage.calls != 1 || invalidChecks != 1 {
		t.Fatalf("no eligible bid: source calls %d, head %v, error %v", outage.calls, n.Head(), err)
	}
	for _, kind := range []protocol.SigningPurpose{protocol.SelectionSigning, protocol.ResultSigning} {
		body, _, err := v.Intent(1, kind)
		if err != nil || body != nil {
			t.Fatalf("closed attempt retained %s intent: %v", kind.String(), err)
		}
	}
	raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{failed, ordinary, invalidRaise}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	if outage.calls != 2 || invalidChecks != 2 || r.Winner.Bid.Amount != ordinary.Input.BidGwei || r.Open.Parent != parent || r.Open.Attempt != 2 || r.Winner.Bid.SequencerIndex != 0 {
		t.Fatal("bidder failure affected selection")
	}
}

func TestInstalledClosedAttemptStopsSigner(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	n := installed(t, t.TempDir(), img)
	v := validatorSigner(t, t.TempDir(), 1)
	fork := validatorSigner(t, t.TempDir(), 1)
	s := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := errors.Join(n.Close(), v.Close(), fork.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(n.head.Time)
	if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{}); !errors.Is(err, rolesigner.ErrAttemptClosed) {
		t.Fatal(err)
	}
	clock = testClock(n.head.Time)
	raw, err := n.Produce(t.Context(), &clock, fork, s, protocol.Quote{BidGwei: 20})
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	if _, err = n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 20}); !errors.Is(err, consensus.ErrSafetyHalt) ||
		errors.Is(err, consensus.ErrSelectionRecovery) || !n.Halted() || !strings.Contains(err.Error(), "installed result belongs to a locally closed attempt") {
		t.Fatalf("closed-attempt history: %v", err)
	}
}

func TestAdmissionBudgetSurvivesSignerRestart(t *testing.T) {
	dir := t.TempDir()
	s := validatorSigner(t, dir, 1)
	o := protocol.Open{Height: 1, Attempt: 1, ProtocolVersion: testkeys.Version}
	if _, err := s.SignOpen(t.Context(), &o, nil); err != nil {
		t.Fatal(err)
	}
	id, err := o.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	record := func(seq, index uint64) error {
		return s.RecordBid(o, seq, 0, protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, SequencerIndex: index, Amount: seq + 1}}, "")
	}
	for i := range rolesigner.MaxProposalChecksPerMember {
		if err := record(i, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = validatorSigner(t, dir, 1)
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := record(rolesigner.MaxProposalChecksPerMember, 0); !errors.Is(err, rolesigner.ErrProposalLimit) {
		t.Fatal("budget reset", err)
	}
	if err := record(rolesigner.MaxProposalChecksPerMember, 64); err != nil {
		t.Fatal("charged another member", err)
	}
	if receipts, err := s.BidReceipts(o); err != nil || len(receipts) != 5 {
		t.Fatalf("missing receipts after restart: %v %d", err, len(receipts))
	}
	if !errors.Is(s.CloseAttempt(o.Height, o.Attempt), rolesigner.ErrAttemptClosed) {
		t.Fatal("close")
	}
	o.Attempt++
	if _, err := s.SignOpen(t.Context(), &o, nil); err != nil {
		t.Fatal(err)
	}
	id, err = o.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	if err := record(0, 0); err != nil {
		t.Fatal("new attempt inherited work usage", err)
	}
}

func TestAmbiguousSelectionDeadline(t *testing.T) {
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	// Interrupt an old Selection, then reopen after new enrollment has stopped.
	img.Schedule = upgradeSchedule(t, start, start+5, start+100)
	for _, boundary := range []string{"signed", "signature"} {
		t.Run(boundary, func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			dir := t.TempDir()
			v := signerWithSource(t, dir, 1, true, img.Schedule)
			s := signerWithSource(t, t.TempDir(), 2, false, img.Schedule)
			defer func() {
				if err := errors.Join(n.Close(), v.Close(), s.Close()); err != nil {
					t.Error(err)
				}
			}()
			clock := testClock(n.head.Time)
			const stop = "interrupted"
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.SelectionSigning && stage == boundary {
					panic(stop)
				}
			}
			func() {
				defer func() {
					if recover() != stop {
						t.Fatal("signer did not reach the interrupted boundary")
					}
				}()
				_, _ = n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 20})
			}()
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			v = signerWithSource(t, dir, 1, true, img.Schedule)
			clock += 10
			if img.Schedule.VersionAt(clock.Now()) != 2 {
				t.Fatal("did not restart across activation")
			}
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.SelectionSigning && stage == "signed" {
					t.Fatal("computed a second Selection signature")
				}
			}
			raw, err := n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 30})
			if boundary == "signed" {
				if !errors.Is(err, rolesigner.ErrSelectionUnresolved) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
					t.Fatalf("ambiguous Selection after deadline: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				r, err := protocol.DecodeRecord(raw)
				if err != nil {
					t.Fatal(err)
				}
				if r.Open.ProtocolVersion != 1 || r.Open.Attempt != 1 || r.Winner.Bid.Amount != 20 || r.Selection.SignedTime > r.Open.SelectionDeadline {
					t.Fatal("recovery changed the original selection")
				}
			}
			attempt, err := v.ActiveAttempt(1, protocol.FirstAttempt)
			if err != nil || attempt != 1 {
				t.Fatal("lost selected attempt", err)
			}
		})
	}
}

func TestSignedHistoryHalt(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	dir := t.TempDir()
	n := installed(t, dir, img)
	// A node that observed the first Selection cannot sign the conflicting history.
	fork := installed(t, t.TempDir(), img)
	v := validatorSigner(t, t.TempDir(), 1)
	v2 := validatorSigner(t, t.TempDir(), 1)
	s := sequencerSigner(t, t.TempDir(), 2)
	s2 := sequencerSigner(t, t.TempDir(), 3)
	defer func() {
		if err := errors.Join(n.Close(), fork.Close(), v.Close(), v2.Close(), s.Close(), s2.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(n.head.Time)
	a, err := n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 10})
	if err != nil {
		t.Fatal(err)
	}
	clock = testClock(fork.head.Time)
	b, err := fork.Produce(t.Context(), &clock, v2, s2, protocol.Quote{BidGwei: 20})
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	t.Run("header observation", func(t *testing.T) {
		observer := installed(t, t.TempDir(), img)
		defer func() { _ = observer.Close() }()
		next, err := protocol.DecodeRecord(a)
		if err != nil {
			t.Fatal(err)
		}
		header := protocol.SignedHeader{Header: next.Header, Signature: next.Signature}
		if err := observer.ObserveNextHeader(header, nil); err != nil {
			t.Fatal(err)
		}
		if err := observer.ObserveNextHeader(header, nil); err != nil {
			t.Fatal("duplicate header", err)
		}
		foreign := header
		foreign.Header.NetworkInstanceID[0] ^= 1
		foreign.Signature = auctionTestSignature(t, v2, protocol.ResultSigning, &foreign.Header)
		if err := observer.ObserveNextHeader(foreign, nil); !errors.Is(err, consensus.ErrInvalidSignedHeader) {
			t.Fatal("foreign network", err)
		}
		early := header
		early.Header.Time = early.Header.ExecutionTime - 1
		early.Signature = auctionTestSignature(t, v2, protocol.ResultSigning, &early.Header)
		if err := observer.ObserveNextHeader(early, nil); !errors.Is(err, consensus.ErrInvalidSignedHeader) || observer.Halted() {
			t.Fatal("accepted completion before execution", err)
		}
		mismatch := *next
		mismatch.Header.ExecutionTime++
		mismatch.Header.Time = max(mismatch.Header.Time, mismatch.Header.ExecutionTime)
		mismatch.Signature = auctionTestSignature(t, v2, protocol.ResultSigning, &mismatch.Header)
		if _, err := observer.round().Verify(t.Context(), &mismatch); err == nil || !strings.Contains(err.Error(), "result header differs from replay") {
			t.Fatal("signed header must agree with the Open execution time", err)
		}
		next.Open.ProtocolVersion++

		header.Header.BodyRoot, err = next.BodyRoot()
		if err != nil {
			t.Fatal(err)
		}
		if err := observer.ObserveNextHeader(header, nil); !errors.Is(err, protocol.ErrInvalidSignatureValues) {
			t.Fatalf("unsigned version change: %v", err)
		}
		header.Signature = auctionTestSignature(t, v2, protocol.ResultSigning, &header.Header)
		next.Header, next.Signature = header.Header, header.Signature
		bad, err := protocol.MarshalSSZ(next)
		if err != nil {
			t.Fatal(err)
		}
		fresh := installed(t, t.TempDir(), img)
		defer func() { _ = fresh.Close() }()
		if err := fresh.Import(t.Context(), bad); err == nil || !strings.Contains(err.Error(), "protocol schedule conflict") {
			t.Fatal("invalid Open version", err)
		}
		if err := observer.ObserveNextHeader(header, nil); !errors.Is(err, consensus.ErrSafetyHalt) || observer.Head() != next.Open.Parent {
			t.Fatalf("authenticated version conflict: %v", err)
		}
	})
	for _, foreignFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("next height conflicting parents/foreign first %t", foreignFirst), func(t *testing.T) {
			observer := installed(t, t.TempDir(), img)
			defer func() { _ = observer.Close() }()
			r, err := protocol.DecodeRecord(a)
			if err != nil {
				t.Fatal(err)
			}
			local := protocol.SignedHeader{Header: r.Header, Signature: r.Signature}
			foreign := local
			foreign.Header.ParentID[0] ^= 1
			foreign.Signature = auctionTestSignature(t, v2, protocol.ResultSigning, &foreign.Header)
			first, second := local, foreign
			if foreignFirst {
				first, second = foreign, local
			}
			err = observer.ObserveNextHeader(first, nil)
			if foreignFirst && !errors.Is(err, consensus.ErrInvalidSignedHeader) || !foreignFirst && err != nil {
				t.Fatalf("first announcement: %v", err)
			}
			if err := observer.ObserveNextHeader(second, nil); !errors.Is(err, consensus.ErrSafetyHalt) || observer.Head() != r.Open.Parent {
				t.Fatalf("conflicting next-height announcements: %v", err)
			}
		})
	}
	// FIPS 204 permits a second signature on the identical signing message.
	alternate, err := protocol.DecodeRecord(a)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := protocol.SigningDigest(protocol.BidSigning, &alternate.Winner.Bid)
	if err != nil {
		t.Fatal(err)
	}
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), crypto.FromECDSA(fixtureFor(s).key))
	if err != nil {
		t.Fatal(err)
	}
	signature, err := key.Sign(rand.Reader, digest[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	alternate.Winner.Signature = protocol.NativeSignature(signature)
	alternateWire, err := protocol.MarshalSSZ(alternate)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Import(t.Context(), alternateWire); err != nil {
		t.Fatal("alternate valid signature", err)
	}
	alternate.Winner.Signature[0] ^= 1
	alternateWire, err = protocol.MarshalSSZ(alternate)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Import(t.Context(), alternateWire); !errors.Is(err, protocol.ErrInvalidSignatureValues) {
		t.Fatal("invalid replacement signature", err)
	}
	forged := append([]byte(nil), b...)
	r, err := protocol.DecodeRecord(forged)
	if err != nil {
		t.Fatal(err)
	}
	r.Signature = protocol.NativeSignature{}
	forged, err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), forged); !errors.Is(err, consensus.ErrInvalidSignedHeader) || !errors.Is(err, protocol.ErrInvalidSignatureValues) {
		t.Fatal("unauthenticated conflict", err)
	}
	if err = n.Import(t.Context(), a); err != nil {
		t.Fatal("unauthenticated conflict blocked history", err)
	}
	first, err := protocol.DecodeRecord(a)
	if err != nil {
		t.Fatal(err)
	}
	published, err := first.PublicReplay()
	if err != nil {
		t.Fatal(err)
	}
	mismatch, err := protocol.DecodeRecord(b)
	if err != nil || len(mismatch.OriginalInput) == 0 {
		t.Fatal("missing delivery", err)
	}
	mismatch.OriginalInput[0] ^= 1
	raw, err := mismatch.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = protocol.DecodeRecord(raw); err != nil {
		t.Fatal("structural decode", err)
	}
	mismatch.Signature[0] ^= 1
	bad, err := mismatch.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	bundle := func(dst *Node, raw []byte) error {
		_, err := dst.ReplayBundle(t.Context(), storage.ReplayBundle{Record: raw}, nil, nil)
		return err
	}
	for _, tc := range []struct {
		name   string
		replay func(*Node, []byte) error
	}{
		{"installed", func(dst *Node, raw []byte) error { return dst.Import(t.Context(), raw) }},
		{"damaged sidecar", bundle},
		{"pending", bundle},
		{"observed bundle", bundle},
		{"observed signed", func(dst *Node, raw []byte) error {
			_, err := dst.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw, Source: []byte{1}}, nil, nil, nil, nil)
			return err
		}},
		{"observed published", func(dst *Node, raw []byte) error {
			return dst.ImportPublishedRecord(t.Context(), raw, published, func() (*l1source.History, error) {
				return nil, errors.New("unexpected History read")
			})
		}},
	} {
		t.Run("conflict before delivery validation/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dst := installed(t, dir, img)
			defer func() { _ = dst.Close() }()
			want := first.Open.Parent
			var sidecar []byte
			switch tc.name {
			case "installed", "damaged sidecar":
				if err := dst.Import(t.Context(), a); err != nil {
					t.Fatal(err)
				}
				want = n.Head()
				if tc.name == "damaged sidecar" {
					key := storage.SignatureSidecarKey(want.H)
					saved, err := dst.cl.Get(key)
					if err != nil {
						t.Fatal(err)
					}
					sidecar = saved
					if err := dst.cl.Put(key, []byte{1}); err != nil {
						t.Fatal(err)
					}
				}
			case "pending":
				if err := dst.prepareRecord(a, first.Open.PublicationPlan, n.Head().ExecutionRoot); err != nil {
					t.Fatal(err)
				}
			default:
				if err := dst.ObserveNextHeader(protocol.SignedHeader{Header: first.Header, Signature: first.Signature}, nil); err != nil {
					t.Fatal(err)
				}
				_, err := dst.ReplaySigned(t.Context(), storage.SignedReplay{Record: raw}, func(protocol.ResultHeader) bool { return false }, nil, nil, nil)
				if !errors.Is(err, ErrInvalidSignedReplay) || dst.Halted() {
					t.Fatal("unrequested conflict", err)
				}
			}
			if err := tc.replay(dst, bad); !errors.Is(err, consensus.ErrInvalidSignedHeader) || dst.Halted() {
				t.Fatal("unauthenticated conflict", err)
			}
			if err := tc.replay(dst, raw); !errors.Is(err, consensus.ErrSafetyHalt) {
				t.Fatal("lost authenticated header", err)
			}
			if sidecar != nil {
				// Restore the local witness required by the independent restart check.
				if err := dst.cl.Put(storage.SignatureSidecarKey(want.H), sidecar); err != nil {
					t.Fatal(err)
				}
			}
			if err := dst.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			dst = reopened
			saved, err := storage.ReadConflictEvidence(dst.cl)
			if err != nil || !dst.Halted() || dst.Head() != want || !bytes.Equal(saved, raw) {
				t.Fatal("lost evidence or changed installed head on restart", err)
			}
		})
	}
	// A distinct parent still shares the same network and height responsibility.
	r.Header.ParentID[0] ^= 1
	d, err := protocol.SigningDigest(protocol.ResultSigning, &r.Header)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := testkeys.Sign(d[:], fixtureFor(v2).key)
	if err != nil {
		t.Fatal(err)
	}
	r.Signature = protocol.NativeSignature(sig)
	b, err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := protocol.DecodeRecord(b); err != nil {
		t.Fatal("conflict must remain structurally decodable", err)
	}
	checkEvidence := func() {
		t.Helper()
		data, err := storage.ReadConflictEvidence(n.cl)
		if err != nil || !bytes.Equal(data, b) || !n.Halted() {
			t.Fatal("lost conflicting delivery", err)
		}
	}
	if err = n.Import(t.Context(), b); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("missing authenticated conflict", err)
	}
	checkEvidence()
	parent := n.Head()
	if err = n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	checkEvidence()
	if n.Head() != parent {
		t.Fatal("halt replaced published head")
	}
	if _, err = n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 30}); !errors.Is(err, consensus.ErrSafetyHalt) {
		t.Fatal("restart lost safety halt", err)
	}
	if data, _, err := n.Export(parent.H); err != nil || !bytes.Equal(data, a) {
		t.Fatal("original history unavailable", err)
	}
}

// At the bid barrier the clock is still on time. The next observation, just
// before preparing Selection, is already past the cutoff.
type selectionCutoffClock struct {
	testClock
	readsAfterBarrier int
}

func (c *selectionCutoffClock) WaitUntil(ctx context.Context, at uint64) error {
	c.readsAfterBarrier = 1
	return c.testClock.WaitUntil(ctx, at)
}

func (c *selectionCutoffClock) Now() uint64 {
	if c.readsAfterBarrier == 2 {
		c.testClock += testClock(consensus.SelectionWindowSeconds + 1)
	}
	if c.readsAfterBarrier > 0 {
		c.readsAfterBarrier++
	}
	return c.testClock.Now()
}

func TestUnsignedSelectionCutoff(t *testing.T) {
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	v := validatorSigner(t, t.TempDir(), 1)
	s := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := errors.Join(n.Close(), v.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	}()
	parent := n.Head()
	clock := selectionCutoffClock{testClock: testClock(parent.Time)}
	if raw, err := n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 20}); !errors.Is(err, rolesigner.ErrAttemptClosed) || len(raw) != 0 || n.Head() != parent {
		t.Fatalf("unsigned Selection past cutoff: result bytes %d, head %v, error %v", len(raw), n.Head(), err)
	}
	next, err := n.Produce(t.Context(), &clock.testClock, v, s, protocol.Quote{BidGwei: 20})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(next)
	if err != nil {
		t.Fatal(err)
	}
	if r.Open.Attempt != 2 || r.Open.Parent != parent {
		t.Fatal("did not retry the same parent at attempt 2")
	}
}

func corruptDutySignature(t *testing.T, db ethdb.KeyValueStore, slot storage.SigningSlot) {
	t.Helper()
	sig, err := slot.ReadSignature(db)
	if err != nil || sig == nil {
		t.Fatal("missing signature", err)
	}
	(*sig)[0] ^= 1
	if err := slot.StoreSignature(db, *sig); err != nil {
		t.Fatal(err)
	}
}

func TestIncompleteBidJournalRecovery(t *testing.T) {
	img := testgenesis.Approved(t)
	const (
		closeAttempt = iota
		replaySelection
		halt

		receiptPrefix  = "bids/"
		metadataPrefix = "bid-journal/"
	)
	for _, tc := range []struct {
		mode               string
		outcome            int
		signed, forbidOpen bool
		journal            string
	}{
		{mode: "tail", outcome: closeAttempt, journal: receiptPrefix},
		{mode: "corrupt SSZ", outcome: closeAttempt, journal: receiptPrefix},
		{mode: "ineligible", outcome: closeAttempt},
		{mode: "missing metadata", outcome: closeAttempt, forbidOpen: true, journal: metadataPrefix},
		{mode: "wrong journal auction", outcome: closeAttempt, forbidOpen: true, journal: metadataPrefix},
		{mode: "signed", outcome: replaySelection, signed: true, journal: receiptPrefix},
		{mode: "signed without metadata", outcome: replaySelection, signed: true, journal: metadataPrefix},
		{mode: "orphan signature", outcome: halt, signed: true},
		{mode: "winner signature", outcome: halt, signed: true},
		{mode: "selection signature", outcome: halt, signed: true},
		{mode: "open signature", outcome: halt, signed: true},
		{mode: "open commitment", outcome: halt, signed: true},
		{mode: "intent conflict", outcome: halt, signed: true},
		{mode: "open envelope corruption", outcome: halt, forbidOpen: true},
		{mode: "publication plan corruption", outcome: halt, forbidOpen: true},
		{mode: "unsigned plan corruption", outcome: halt, forbidOpen: true},
		{mode: "missing open intent", outcome: halt, forbidOpen: true},
	} {
		mode := tc.mode
		t.Run(mode, func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			dir := t.TempDir()
			v := validatorSigner(t, dir, 1)
			s := sequencerSigner(t, t.TempDir(), 2)
			defer func() { _ = n.Close(); _ = v.Close(); _ = s.Close() }()
			clock := testClock(n.head.Time)
			o, sig, err := n.auction().SignOpen(t.Context(), &clock, v, protocol.FirstAttempt)
			if err != nil {
				t.Fatal(err)
			}
			if tc.signed {
				const stop = "saved selection"
				v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
					if p == protocol.SelectionSigning && stage == "signature" {
						panic(stop)
					}
				}
				func() {
					defer func() {
						if recover() != stop {
							t.Fatal("no signed selection")
						}
					}()
					_, _ = n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 12})
				}()
			} else {
				for i, amount := range []uint64{10, 12} {
					r := protocol.AuctionRecord{Open: o, OpenSignature: sig}
					if err := n.auction().SignBid(t.Context(), &clock, s, &r, 0, protocol.Quote{BidGwei: amount}); err != nil {
						t.Fatal(err)
					}
					if mode == "ineligible" && i == 1 {
						r.Winner.Bid.SequencerIndex = 64
					}
					if err := v.RecordBid(o, uint64(i), o.OpenTime, r.Winner, ""); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.journal != "" {
				it := db.NewIterator([]byte(tc.journal), nil)
				var last []byte
				for it.Next() {
					last = bytes.Clone(it.Key())
				}
				it.Release()
				if last == nil {
					t.Fatal("missing fixture row")
				}
				switch mode {
				case "wrong journal auction":
					j, readErr := storage.ReadBidJournal(db, o)
					if readErr != nil {
						t.Fatal(readErr)
					}
					j.AuctionID[0] ^= 1
					raw, encodeErr := protocol.MarshalSSZ(&j)
					if encodeErr != nil {
						t.Fatal(encodeErr)
					}
					err = db.Put(last, raw)
				case "corrupt SSZ":
					err = db.Put(last, make([]byte, 8))
				default:
					err = db.Delete(last)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			key := binary.BigEndian.AppendUint64([]byte{byte(protocol.SelectionSigning)}, o.Height)
			intentKey := append(key, 0)
			slot := storage.NewSigningSlot(protocol.SelectionSigning, o.Height)
			switch mode {
			case "orphan signature":
				err = db.Delete(intentKey)
			case "open commitment", "open envelope corruption", "publication plan corruption", "unsigned plan corruption", "missing open intent":
				key := binary.BigEndian.AppendUint64([]byte{byte(protocol.OpenSigning)}, o.Height)
				key = binary.BigEndian.AppendUint64(key, o.Attempt)
				key = append(key, 0)
				if mode == "missing open intent" {
					err = db.Delete(key)
					break
				}
				raw, readErr := db.Get(key)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if mode == "open commitment" {
					raw[0] ^= 1 // request ID, leaving the Open itself intact
				} else {
					original, plan, readErr := storage.NewSigningSlot(protocol.OpenSigning, o.Height, o.Attempt).ReadIntent(db)
					if readErr != nil {
						t.Fatal(readErr)
					}
					damaged := o
					if mode == "publication plan corruption" || mode == "unsigned plan corruption" {
						damaged.PublicationPlan[0] ^= 1
					} else {
						damaged.BidDeadline++
					}
					body, encodeErr := protocol.MarshalSSZ(&damaged)
					if encodeErr != nil {
						t.Fatal(encodeErr)
					}
					copy(raw[len(raw)-len(plan)-len(original):], body)
				}
				err = db.Put(key, raw)
				if err == nil && mode == "unsigned plan corruption" {
					key[len(key)-1] = 1 // retain only the reserved Open intent
					err = db.Delete(key)
				}
			case "selection signature", "open signature":
				if mode == "open signature" {
					slot = storage.NewSigningSlot(protocol.OpenSigning, o.Height, o.Attempt)
				}
				corruptDutySignature(t, db, slot)
			case "winner signature", "intent conflict":
				raw, readErr := db.Get(intentKey)
				if readErr != nil {
					t.Fatal(readErr)
				}
				body, materials, readErr := slot.ReadIntent(db)
				if readErr != nil {
					t.Fatal(readErr)
				}
				saved, readErr := rolesigner.DecodeSelectionMaterials(body, materials)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if mode == "winner signature" {
					saved.Record.Winner.Signature[0] ^= 1
				} else {
					saved.Record.Selection.WinningBid[0] ^= 1
				}
				changed, encodeErr := protocol.MarshalSSZ(saved)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				err = db.Put(intentKey, append(raw[:len(raw)-len(materials)], changed...))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, dir, 1)
			p := Production{Offers: []consensus.Offer{{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 20}}}}
			if tc.forbidOpen {
				p.OnPublicAuction = func(a protocol.PublicAuction) { t.Errorf("published unusable Open %d", a.Open.Attempt) }
			}
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if tc.forbidOpen && p == protocol.OpenSigning {
					t.Errorf("entered Open signing stage %s", stage)
				}
				if p == protocol.SelectionSigning && stage == "signed" {
					t.Fatal("new selection signature")
				}
			}
			raw, err := n.ProduceBlock(t.Context(), &clock, v, p)
			attempt, readErr := v.ActiveAttempt(o.Height, protocol.FirstAttempt)
			if readErr != nil {
				t.Fatal(readErr)
			}
			switch tc.outcome {
			case halt:
				if !errors.Is(err, consensus.ErrSelectionRecovery) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || attempt != 1 || len(raw) != 0 || n.Head() != o.Parent {
					t.Fatal("unrecoverable duty", attempt, err)
				}
				return
			case replaySelection:
				if err != nil || attempt != 1 {
					t.Fatal("lost signed duty", attempt, err)
				}
				r, err := protocol.DecodeRecord(raw)
				if err != nil || r.Winner.Bid.Amount != 12 || r.Open != o {
					t.Fatal("changed winner", err)
				}
				if err = n.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
				if n.native.Members[0].BidBalanceGwei != 19988 {
					t.Fatal("incorrect debit")
				}
				return
			}
			if !errors.Is(err, rolesigner.ErrAttemptClosed) || attempt != 2 || len(raw) != 0 || n.Head() != o.Parent {
				t.Fatal("unsafe recovery", attempt, err)
			}
			if body, _, err := v.Intent(o.Height, protocol.SelectionSigning); err != nil || body != nil {
				t.Fatal("selection reserved", err)
			}
			if mode == "corrupt SSZ" {
				v.OnSigningStage = nil
				for _, want := range []struct{ height, attempt uint64 }{{o.Height, 2}, {o.Height + 1, 1}} {
					raw, err := n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 12})
					if err != nil {
						t.Fatalf("produce height %d: %v", want.height, err)
					}
					r, err := protocol.DecodeRecord(raw)
					if err != nil || r.Open.Height != want.height || r.Open.Attempt != want.attempt || protocol.CommitResult(r.Header.Kind) != protocol.Normal {
						t.Fatal("unexpected recovery result", want, err)
					}
					if err := n.Import(t.Context(), raw); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestSelectionRecoveryWithAdvancedAttempt(t *testing.T) {
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	dir := t.TempDir()
	v := validatorSigner(t, dir, 1)
	seq := sequencerSigner(t, t.TempDir(), 2)
	defer func() { _ = n.Close(); _ = seq.Close() }()
	parent := n.Head()
	clock := testClock(parent.Time)
	if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{}); !errors.Is(err, rolesigner.ErrAttemptClosed) {
		t.Fatal(err)
	}
	var selected protocol.Open
	const stop = "published selection"
	publish := func(a protocol.PublicAuction) {
		if a.Winner != nil {
			selected = a.Open
			panic(stop)
		}
	}
	func() {
		defer func() {
			if recover() != stop || selected.Attempt != 2 {
				t.Fatal("missing attempt 2 Selection")
			}
		}()
		_, _ = n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{{Index: 0, Signer: seq, Input: protocol.Quote{BidGwei: 12}}}, OnPublicAuction: publish})
	}()
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := storage.OpenSignerJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.AdvanceAttempt(db, selected.Height, 3, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	v = validatorSigner(t, dir, 1)
	defer func() { _ = v.Close() }()
	publish = func(a protocol.PublicAuction) { t.Errorf("published attempt %d", a.Open.Attempt) }
	v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if stage == "signed" {
			t.Errorf("signed %s", p.String())
		}
	}
	raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{{Index: 0, Signer: seq, Input: protocol.Quote{BidGwei: 14}}}, OnPublicAuction: publish})
	if !errors.Is(err, consensus.ErrSafetyHalt) || !errors.Is(err, consensus.ErrSelectionRecovery) || !n.Halted() || len(raw) != 0 || n.Head() != parent {
		t.Fatal("unsafe recovery", err)
	}
	next := selected
	next.Attempt = 3
	if sig, err := v.SignOpen(t.Context(), &next, nil); !errors.Is(err, storage.ErrConflictingSigningIntent) || len(sig) != 0 {
		t.Errorf("direct Open signed: %v", err)
	}
	if body, _, err := v.Intent(selected.Height, protocol.OpenSigning, 3); err != nil || body != nil {
		t.Fatal("reserved conflicting Open", err)
	}
}

func TestOpenRecoveryRetriesMissingParent(t *testing.T) {
	f := newRequestNodes(t, testgenesis.Approved(t))
	a := f.n.auction()
	original, sig, err := a.SignOpen(t.Context(), &f.clock, f.val, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	a = Production{BeforeOpen: func() error { t.Fatal("recovery consulted fresh Open readiness"); return nil }}.auction(f.n)
	chain := a.Chain
	a.Chain = &limitedParentReads{ChainContext: chain}
	a.Publish = func(*protocol.AuctionRecord) { t.Fatal("published without the execution parent") }
	if raw, err := a.Produce(t.Context(), &f.clock, f.val, nil); err == nil || err.Error() != "execution parent unavailable" || len(raw) != 0 {
		t.Fatal("expected retryable parent error", err)
	}
	a.Chain = chain
	planned := a.Planned
	unavailable := errors.New("L1 history temporarily unavailable")
	a.Planned = func(common.Hash) (l1source.Anchor, error) { return l1source.Anchor{}, unavailable }
	if raw, err := a.Produce(t.Context(), &f.clock, f.val, nil); !errors.Is(err, unavailable) || errors.Is(err, consensus.ErrSelectionRecovery) || len(raw) != 0 {
		t.Fatal("expected retryable plan lookup", err)
	}
	a.Planned = planned
	f.val.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if stage == "signed" {
			t.Fatalf("signed %s again", p.String())
		}
	}
	restored, again, err := a.SignOpen(t.Context(), &f.clock, f.val, protocol.FirstAttempt)
	if err != nil || restored != original || !bytes.Equal(sig, again) {
		t.Fatal("lost original Open", err)
	}
}

func TestProductionSigningRecovery(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"temporary read failure", nil},
		{"parent", storage.ErrConflictingSigningIntent},
		{"result", storage.ErrInvalidStoredSignature},
		{"orphan Result", storage.ErrConflictingSigningIntent},
		{"malformed materials", storage.ErrConflictingSigningIntent},
		{"header mismatch", storage.ErrConflictingSigningIntent},
		{"replay mismatch", storage.ErrConflictingSigningIntent},
		{"decision window", storage.ErrConflictingSigningIntent},
		{"signer key", storage.ErrConflictingSigningIntent},
		{"winner signature", storage.ErrConflictingSigningIntent},
		{"candidate bytes", storage.ErrConflictingSigningIntent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := installed(t, t.TempDir(), img)
			dir := t.TempDir()
			v := validatorSigner(t, dir, 1)
			s := sequencerSigner(t, t.TempDir(), 2)
			defer func() { _ = n.Close(); _ = v.Close(); _ = s.Close() }()
			head := n.Head()
			clock := testClock(head.Time)
			original, err := n.Produce(t.Context(), &clock, v, s, protocol.Quote{BidGwei: 12})
			if err != nil {
				t.Fatal(err)
			}
			if tc.cause == nil {
				round := n.auction()
				round.PublicKey = func(protocol.KeyRecord) ([]byte, error) { return nil, protocol.ErrPublicKeyUnavailable }
				if raw, err := round.RecoverResult(t.Context(), v); !errors.Is(err, protocol.ErrPublicKeyUnavailable) || errors.Is(err, storage.ErrConflictingSigningIntent) || raw != nil {
					t.Fatal("temporary key lookup failure classified as a conflict", err)
				}
				unavailable := errors.New("signing guard read unavailable")
				v.SigningGuard = func() error { return unavailable }
				if raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{}); !errors.Is(err, unavailable) || n.Halted() || len(raw) != 0 {
					t.Fatal("temporary failure stopped recovery", err)
				}
				v.SigningGuard = nil
				if raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{}); err != nil || !bytes.Equal(raw, original) {
					t.Fatal("lost original Result", err)
				}
				return
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			slot := storage.NewSigningSlot(protocol.ResultSigning, head.H+1)
			key := binary.BigEndian.AppendUint64([]byte{byte(protocol.ResultSigning)}, head.H+1)
			intentKey := append(key, 0)
			switch tc.name {
			case "parent":
				parent := head.BlockID
				parent[0] ^= 1
				err = db.Put(binary.BigEndian.AppendUint64([]byte("signing-parent/"), head.H+1), parent[:])
			case "result":
				sig, readErr := slot.ReadSignature(db)
				if readErr != nil || sig == nil {
					t.Fatal("missing Result", readErr)
				}
				(*sig)[0] ^= 1
				err = slot.StoreSignature(db, *sig)
			case "orphan Result":
				err = db.Delete(intentKey)
				clock++
			default:
				raw, readErr := db.Get(intentKey)
				if readErr != nil {
					t.Fatal(readErr)
				}
				sealed, materials, readErr := slot.ReadIntent(db)
				if readErr != nil {
					t.Fatal(readErr)
				}
				prefix := raw[:len(raw)-len(materials)]
				if tc.name == "malformed materials" {
					materials = []byte{1}
				} else {
					var saved protocol.ResultMaterials
					if err := protocol.UnmarshalSSZ(&saved, materials); err != nil {
						t.Fatal(err)
					}
					switch tc.name {
					case "header mismatch":
						saved.Record.Header.Time++
					case "decision window":
						saved.Record.Decision.DecisionWindowStart++
					case "signer key":
						saved.Record.SignerKeys[0].PublicKey[0] ^= 1
					case "winner signature":
						saved.Record.Winner.Signature[0] ^= 1
					case "candidate bytes":
						saved.Record.OriginalInput[0] ^= 1
					case "replay mismatch":
						// Keep the sealed header and materials identical so the
						// disagreement is only visible after executing the record.
						saved.Record.Header.ConsensusRoot[0] ^= 1
						header, encodeErr := protocol.MarshalSSZ(&saved.Record.Header)
						if encodeErr != nil {
							t.Fatal(encodeErr)
						}
						copy(prefix[len(prefix)-len(sealed):], header)
					}
					materials, err = protocol.MarshalSSZ(&saved)
					if err != nil {
						t.Fatal(err)
					}
				}
				err = db.Put(intentKey, append(prefix, materials...))
			}
			if err = errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, dir, 1)
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if stage == "signed" || tc.name == "orphan Result" {
					t.Errorf("unexpected signing stage %v %s", p, stage)
				}
			}
			raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{})
			if tc.name == "orphan Result" {
				if closeErr := v.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				db, openErr := storage.OpenSignerJournal(dir)
				if openErr != nil {
					t.Fatal(openErr)
				}
				if exists, readErr := db.Has(intentKey); readErr != nil || exists {
					t.Error("recreated Result intent", readErr)
				}
				sig, readErr := slot.ReadSignature(db)
				record, decodeErr := protocol.DecodeRecord(original)
				if readErr != nil || decodeErr != nil || sig == nil || !bytes.Equal(*sig, record.Signature) {
					t.Error("lost original signature", readErr, decodeErr)
				}
				if closeErr := db.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				v = validatorSigner(t, dir, 1)
			}
			if !errors.Is(err, tc.cause) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || len(raw) != 0 || n.Head() != head {
				t.Fatalf("halted %t, error %v", n.Halted(), err)
			}
			if tc.name == "replay mismatch" && !strings.Contains(err.Error(), "sealed result differs from replay") {
				t.Fatal("did not reach replay comparison", err)
			}
			if _, err = n.ProduceBlock(t.Context(), &clock, v, Production{}); !errors.Is(err, consensus.ErrSafetyHalt) || errors.Is(err, tc.cause) {
				t.Fatal("retried after halt", err)
			}
		})
	}
}

func TestResultWitnessRecovery(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, tc := range []struct {
		name string
		kind protocol.CommitResult
	}{
		{"NORMAL missing", protocol.Normal},
		{"NORMAL substituted proof", protocol.Normal},
		{"NO_REVEAL extra", protocol.NoReveal},
		{"INVALID_PAYLOAD extra", protocol.InvalidPayload},
		{"INVALID_PAYLOAD missing fault witness", protocol.InvalidPayload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestNodes(t, img)
			invalidProof := tc.name == "INVALID_PAYLOAD missing fault witness"
			count := 1
			if invalidProof {
				// The receipt retains both witnesses. Only the first is
				// needed to establish the fault and recover the Result.
				count = 2
			}
			f.normal(f.creationTransactions(count, 1000)...)
			reveals := f.creationReveals(1, count)
			if invalidProof {
				// Commit the invalid PoP before signing the Bid. Its preimage
				// is required to authenticate this specific fault.
				reveals[0].Proof[0] ^= 1
			}
			refs, witnesses := revealInputs(t, f.n.image.NetworkInstanceID(), reveals)
			offer := consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 1}}
			switch tc.kind {
			case protocol.Normal:
				offer.Input.KeyReveals = refs
				offer.KeyRevealWitnesses = witnesses
			case protocol.NoReveal:
				offer.Deliver = func(ctx context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
					return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, sel.Selection.RevealDeadline)
				}
			case protocol.InvalidPayload:
				if invalidProof {
					input, err := protocol.MarshalSSZ(&protocol.CandidateInput{KeyReveals: refs})
					if err != nil {
						t.Fatal(err)
					}
					offer = f.committedCandidate(0, f.seq, input, common.Hash{}, witnesses...)
				} else {
					offer = f.committedCandidate(0, f.seq, []byte{0xff}, common.Hash{})
				}
			}
			dir := t.TempDir()
			v := validatorSigner(t, dir, 1)
			head := f.n.Head()
			raw, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{Offers: []consensus.Offer{offer}})
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(raw)
			if err != nil || protocol.CommitResult(r.Header.Kind) != tc.kind {
				t.Fatal("wrong Result", err)
			}
			if restored, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{}); err != nil || !bytes.Equal(restored, raw) {
				t.Fatal("valid recovery failed", err)
			}
			if err := checkInstalledDecision(v, r); err != nil {
				t.Fatal("valid Result history rejected", err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			verified, err := f.n.round().Verify(t.Context(), r)
			if err != nil || !verified.Replay.Matches(r) {
				t.Fatal("valid Result failed verification", err)
			}
			stored, err := f.n.round().VerifyStored(t.Context(), r, verified.Replay)
			if err != nil || stored.Head != verified.Head {
				t.Fatal("stored replay changed successor", err)
			}
			other := *r
			other.OriginalInput = append(bytes.Clone(r.OriginalInput), 0)
			if _, err := f.n.round().VerifyStored(t.Context(), &other, verified.Replay); err == nil || !strings.Contains(err.Error(), "differs from stored replay") {
				t.Fatal("stored replay must match the exact delivery", err)
			}
			if invalidProof && r.Decision.Predicate != consensus.InvalidKeyReveal {
				t.Fatal("expected KeyReveal penalty")
			}
			if tc.kind == protocol.Normal || invalidProof {
				if len(r.KeyRevealWitnesses) != 1 {
					t.Fatal("missing fixture witness")
				}
				if tc.name == "NORMAL substituted proof" {
					r.KeyRevealWitnesses[0].Proof[0] ^= 1
				} else {
					r.KeyRevealWitnesses = nil
				}
			} else {
				if len(r.KeyRevealWitnesses) != 0 {
					t.Fatal("unexpected fixture witness")
				}
				r.KeyRevealWitnesses = witnesses
			}
			if _, err := f.n.round().Verify(t.Context(), r); err == nil {
				t.Fatal("verified inconsistent witnesses")
			}
			if _, err := f.n.round().VerifyStored(t.Context(), r, verified.Replay); err == nil {
				t.Fatal("stored replay bypassed witness verification")
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			key := binary.BigEndian.AppendUint64([]byte{byte(protocol.ResultSigning)}, r.Header.Height)
			key = append(key, 0)
			intent, err := db.Get(key)
			if err != nil {
				t.Fatal(err)
			}
			_, materials, err := storage.NewSigningSlot(protocol.ResultSigning, r.Header.Height).ReadIntent(db)
			if err != nil {
				t.Fatal(err)
			}
			var saved protocol.ResultMaterials
			if err := protocol.UnmarshalSSZ(&saved, materials); err != nil {
				t.Fatal(err)
			}
			saved.Record.KeyRevealWitnesses = r.KeyRevealWitnesses
			changed, err := protocol.MarshalSSZ(&saved)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.Put(key, append(intent[:len(intent)-len(materials)], changed...)), db.Close()); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, dir, 1)
			defer func() { _ = v.Close() }()
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) { t.Errorf("unexpected %s %s", p, stage) }
			r.Signature = nil
			if sig, err := v.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), saved.Recovery.RecoveryRound); !errors.Is(err, storage.ErrConflictingSigningIntent) || len(sig) != 0 {
				t.Fatal("signer returned a signature for inconsistent witnesses", err)
			}
			recovered, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{})
			if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !f.n.Halted() || len(recovered) != 0 || f.n.Head() != head {
				t.Fatal("bad witness recovery", err)
			}
		})
	}
}

func TestOrphanNoticeSignatureRecovery(t *testing.T) {
	n := installed(t, t.TempDir(), testgenesis.Approved(t))
	dir := t.TempDir()
	v := validatorSigner(t, dir, 1)
	s := sequencerSigner(t, t.TempDir(), 2)
	defer func() { _ = n.Close(); _ = s.Close() }()
	head := n.Head()
	clock := testClock(head.Time)
	outage := errors.New("delivery interrupted")
	offers := []consensus.Offer{{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 10}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
		return consensus.Delivery{}, outage
	}}}
	if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: offers}); !errors.Is(err, outage) {
		t.Fatal(err)
	}
	clock += 10
	const stop = "Notice persisted"
	v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.NoticeSigning && stage == "signature" {
			panic(stop)
		}
	}
	func() {
		defer func() {
			if recover() != stop {
				t.Fatal("did not reach Notice signature")
			}
		}()
		_, _ = n.ProduceBlock(t.Context(), &clock, v, Production{Offers: offers})
	}()
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	h := head.H + 1
	slot := storage.NewSigningSlot(protocol.NoticeSigning, h, 1)
	db, err := storage.OpenSignerJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := slot.ReadSignature(db)
	if err != nil || sig == nil {
		t.Fatal("missing original signature", err)
	}
	key := binary.BigEndian.AppendUint64([]byte{byte(protocol.NoticeSigning)}, h)
	key = binary.BigEndian.AppendUint64(key, 1)
	key = append(key, 0)
	if err := errors.Join(db.Delete(key), db.Close()); err != nil {
		t.Fatal(err)
	}
	v = validatorSigner(t, dir, 1)
	clock += 10
	v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.NoticeSigning || stage == "signed" {
			t.Errorf("unexpected %s %s", p, stage)
		}
	}
	raw, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: offers})
	if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || len(raw) != 0 || n.Head() != head {
		t.Error("unsafe Notice recovery", err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = storage.OpenSignerJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if exists, err := db.Has(key); err != nil || exists {
		t.Error("recreated Notice intent", err)
	}
	if got, err := slot.ReadSignature(db); err != nil || got == nil || !bytes.Equal(*got, *sig) {
		t.Error("changed Notice signature", err)
	}
}

func TestPreResultWitnessRecovery(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, tc := range []struct {
		damage   string
		prepared bool
	}{
		{"intact", false}, {"missing", false}, {"extra", false}, {"substituted proof", false}, {"candidate bytes", false},
		{"intact", true}, {"missing", true}, {"candidate bytes", true},
	} {
		name := tc.damage
		if tc.prepared {
			name = "prepared " + name
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRequestNodes(t, img)
			f.normal(f.creationTransactions(1, 1000)...)
			head := f.n.Head()
			refs, witnesses := revealInputs(t, f.n.image.NetworkInstanceID(), f.creationReveals(1, 1))
			vDir, sDir := t.TempDir(), t.TempDir()
			v, s := validatorSigner(t, vDir, 1), sequencerSigner(t, sDir, 2)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			clock := interruptDeliveryClock{testClock: f.clock}
			offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 1, KeyReveals: refs}, KeyRevealWitnesses: witnesses}
			if tc.prepared {
				input, err := protocol.MarshalSSZ(&offer.Input.CandidateInput)
				if err != nil {
					t.Fatal(err)
				}
				offer.Deliver = func(_ context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
					clock.testClock = testClock(sel.Selection.RevealDeadline + 1)
					return consensus.Delivery{OriginalInput: input, KeyRevealWitnesses: witnesses}, nil
				}
			}
			a := f.n.auction()
			var selected protocol.AuctionRecord
			a.Publish = func(r *protocol.AuctionRecord) {
				if len(r.SelectionSignature) != 0 {
					selected = *r
					clock.onWait = cancel // Stop at the execution wait after the receipt is durable.
				}
			}
			_, err := a.Produce(ctx, &clock, v, []consensus.Offer{offer})
			if tc.prepared {
				if err == nil || err.Error() != "delivery outside frozen window" {
					t.Fatal("expected late delivery", err)
				}
			} else if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			f.clock = clock.testClock
			o := selected.Open
			plan, err := f.n.PublicPlan(o.PublicationPlan)
			if err != nil {
				t.Fatal(err)
			}
			var raw []byte
			var receipt []byte
			if tc.prepared {
				_, raw, err = v.PreparedDelivery(o.Height)
				receipt = binary.BigEndian.AppendUint64([]byte("prepared-delivery/"), o.Height)
			} else {
				_, raw, err = v.ReceivedDelivery(o.Height, 0)
				receipt = receivedDeliveryKey(o.Height, 0)
			}
			if err != nil || len(raw) == 0 {
				t.Fatal("missing receipt", err)
			}
			if body, _, err := v.Intent(o.Height, protocol.ResultSigning); err != nil || body != nil {
				t.Fatal("interrupted after Result reservation", err)
			}
			if err := errors.Join(v.Close(), s.Close()); err != nil {
				t.Fatal(err)
			}

			// Damage the same envelope independently in both journals, leaving
			// the signed Bid and the receipt timestamp untouched.
			d, err := protocol.DecodeCandidateDelivery(raw, selected.Winner.Descriptor)
			if err != nil || len(d.KeyRevealWitnesses) != 1 {
				t.Fatal("bad fixture", err)
			}
			switch tc.damage {
			case "extra":
				d.KeyRevealWitnesses = append(d.KeyRevealWitnesses, d.KeyRevealWitnesses[0])
			case "missing":
				d.KeyRevealWitnesses = nil
			case "substituted proof":
				d.KeyRevealWitnesses[0].Proof[0] ^= 1
			case "candidate bytes":
				d.OriginalInput[0] ^= 1
			}
			changed, err := protocol.MarshalSSZ(&d)
			if err != nil {
				t.Fatal(err)
			}
			bid := binary.BigEndian.AppendUint64([]byte{byte(protocol.BidSigning)}, o.Height)
			bid = binary.BigEndian.AppendUint64(bid, o.Attempt)
			bid = binary.BigEndian.AppendUint64(bid, selected.Winner.Bid.Amount)
			for dir, key := range map[string][]byte{sDir: append(bid, 0), vDir: receipt} {
				db, err := storage.OpenSignerJournal(dir)
				if err != nil {
					t.Fatal(err)
				}
				entry, err := db.Get(key)
				if err != nil || !bytes.HasSuffix(entry, raw) {
					t.Fatal("wrong journal entry", err)
				}
				// Re-encode the receipt length so missing and extra witnesses
				// reach the commitment checks after decoding the journal.
				if dir == vDir && !tc.prepared {
					if err = db.Delete(key); err == nil {
						err = storage.StoreReceivedDelivery(db, o.Height, 0, binary.LittleEndian.Uint64(entry), changed)
					}
				} else {
					err = db.Put(key, append(bytes.TrimSuffix(entry, raw), changed...))
				}
				if err := errors.Join(err, db.Close()); err != nil {
					t.Fatal(err)
				}
			}
			v, s = validatorSigner(t, vDir, 1), sequencerSigner(t, sDir, 2)
			defer func() { _ = v.Close(); _ = s.Close() }()
			got, bidErr := f.n.BuildPoolBid(t.Context(), &f.clock, s, nil, o, selected.OpenSignature, 0, consensus.PoolBidPrices{})
			input, deliveryErr := f.n.SelectedInput(s, &selected, plan, 0)
			result, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{})
			if tc.damage == "intact" {
				if bidErr != nil || got.Bid != selected.Winner.Bid || !bytes.Equal(got.Signature, selected.Winner.Signature) || deliveryErr != nil || !bytes.Equal(input, raw) || err != nil {
					t.Fatal("valid recovery failed", bidErr, deliveryErr, err)
				}
				r, err := protocol.DecodeRecord(result)
				if err != nil || protocol.CommitResult(r.Header.Kind) != protocol.Normal {
					t.Fatal("expected NORMAL", err)
				}
				return
			}
			if body, _, err := v.Intent(o.Height, protocol.NoticeSigning, 1); err != nil || body != nil {
				t.Error("unexpected Notice intent", err)
			}
			if bidErr == nil || len(got.Signature) != 0 || deliveryErr == nil || len(input) != 0 {
				t.Error("reused damaged bid or delivery", bidErr, deliveryErr)
			}
			if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !f.n.Halted() || len(result) != 0 || f.n.Head() != head {
				t.Error("unsafe receipt recovery", err)
			}
			if body, _, err := v.Intent(o.Height, protocol.ResultSigning); err != nil || body != nil {
				t.Error("unexpected Result intent", err)
			}
		})
	}
}

func TestCorruptUnsignedNoticeRecovery(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, damage := range []string{"malformed", "wrong selection", "wrong auction", "overlap"} {
		t.Run(damage, func(t *testing.T) {
			t.Parallel()
			n := installed(t, t.TempDir(), img)
			dir := t.TempDir()
			v, s := validatorSigner(t, dir, 1), sequencerSigner(t, t.TempDir(), 2)
			defer func() { _ = n.Close(); _ = v.Close(); _ = s.Close() }()
			head := n.Head()
			clock := testClock(head.Time)
			offer := interruptFirstDelivery(t, n, nil, &clock, v, s)
			round := uint64(1)
			if damage == "overlap" {
				round = 2
				outage := errors.New("first recovery interrupted")
				offer.Deliver = func(_ context.Context, _ protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
					clock = testClock(d.Notice.Notice.RevealDeadline + 1)
					return consensus.Delivery{}, outage
				}
				if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
					t.Fatal(err)
				}
			}
			const stop = "Notice reserved"
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.NoticeSigning && stage == "intent" {
					if body, _, err := v.Intent(1, p, round); err == nil && body != nil {
						panic(stop)
					}
				}
			}
			func() {
				defer func() {
					if recover() != stop {
						t.Fatal("missed Notice reservation")
					}
				}()
				_, _ = n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}})
			}()
			duty, err := v.AuctionDuty(1, protocol.FirstAttempt)
			if err != nil || duty.Selection == nil {
				t.Fatal(err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			slot := storage.NewSigningSlot(protocol.NoticeSigning, 1, round)
			body, _, err := slot.ReadIntent(db)
			if err != nil {
				t.Fatal(err)
			}
			var notice protocol.RecoveryNotice
			if err := protocol.UnmarshalSSZ(&notice, body); err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "wrong selection":
				notice.SelectionID[0] ^= 1
			case "wrong auction":
				notice.AuctionID[0] ^= 1
			case "overlap":
				r := &duty.Selection.Record
				notice, err = protocol.NewRecoveryNotice(r.Open, r.Selection, round, notice.NoticeTime-1)
				if err != nil {
					t.Fatal(err)
				}
			}
			changed, err := protocol.MarshalSSZ(&notice)
			if err != nil {
				t.Fatal(err)
			}
			if damage == "malformed" {
				changed = changed[:1]
			}
			key := binary.BigEndian.AppendUint64([]byte{byte(protocol.NoticeSigning)}, 1)
			key = append(binary.BigEndian.AppendUint64(key, round), 0)
			row, err := db.Get(key)
			if err != nil {
				t.Fatal(err)
			}
			prefix := bytes.TrimSuffix(row, body)
			binary.LittleEndian.PutUint64(prefix[common.HashLength:], uint64(len(changed)))
			if err := errors.Join(db.Put(key, append(prefix, changed...)), db.Close()); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, dir, 1)
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if stage == "signed" {
					t.Errorf("unexpected signing %s", p)
				}
			}
			result, err := n.ProduceBlock(t.Context(), &clock, v, Production{})
			if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() || len(result) != 0 || n.Head() != head {
				t.Fatal("unsafe unsigned Notice recovery", err)
			}
		})
	}
}

func TestSealedResultRecoveryJournal(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, tc := range []struct {
		name          string
		kind          protocol.CommitResult
		clearRecovery bool
		corrupt       protocol.SigningPurpose
		badRequest    bool
		intact        bool
		round         uint64
	}{
		{name: "NORMAL original window missing receipt", kind: protocol.Normal, round: 0},
		{name: "NORMAL invalid Open signature", kind: protocol.Normal, corrupt: protocol.OpenSigning},
		{name: "NORMAL invalid Selection signature", kind: protocol.Normal, corrupt: protocol.SelectionSigning},
		{name: "NORMAL conflicting Selection request", kind: protocol.Normal, badRequest: true},
		{name: "NORMAL intact", kind: protocol.Normal, round: 1, intact: true},
		{name: "NORMAL cleared recovery", kind: protocol.Normal, round: 1, clearRecovery: true},
		{name: "NORMAL missing receipt", kind: protocol.Normal, round: 1},
		{name: "INVALID_PAYLOAD missing receipt", kind: protocol.InvalidPayload, round: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRequestNodes(t, img)
			head := f.n.Head()
			dir := t.TempDir()
			v := validatorSigner(t, dir, 1)
			defer func() { _ = v.Close() }()
			offer := consensus.Offer{Signer: f.seq, Input: protocol.Quote{BidGwei: 1}}
			if tc.kind == protocol.InvalidPayload {
				offer = f.committedCandidate(0, f.seq, []byte{0xff}, common.Hash{})
			}
			if tc.round > 0 {
				deliver := offer.Deliver
				outage := errors.New("delivery interrupted")
				offer.Deliver = func(_ context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
					f.clock = testClock(sel.Selection.RevealDeadline + 1)
					return consensus.Delivery{}, outage
				}
				if _, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
					t.Fatal(err)
				}
				offer.Deliver = deliver
			}
			interruptResultReservation(t, f.n, nil, &f.clock, v, offer)
			header, materials, err := v.Intent(1, protocol.ResultSigning)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := rolesigner.DecodeResultMaterials(header, materials)
			if err != nil || sealed.Recovery.RecoveryRound != tc.round || sealed.Record.Header.Kind != uint8(tc.kind) {
				t.Fatal("wrong sealed duty", err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.intact {
				v = validatorSigner(t, dir, 1)
				raw, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{})
				if err != nil {
					t.Fatal(err)
				}
				r, err := protocol.DecodeRecord(raw)
				if err != nil || r.Header != sealed.Record.Header {
					t.Fatal("wrong recovered Result", err)
				}
				if err := checkInstalledDecision(v, r); err != nil {
					t.Fatal(err)
				}
				return
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			wantErr := storage.ErrConflictingSigningIntent
			if tc.corrupt != 0 {
				slot := storage.NewSigningSlot(tc.corrupt, 1)
				if tc.corrupt == protocol.OpenSigning {
					slot = storage.NewSigningSlot(tc.corrupt, 1, sealed.Record.Open.Attempt)
				}
				corruptDutySignature(t, db, slot)
				wantErr = storage.ErrInvalidStoredSignature
			} else if tc.badRequest {
				key := append(binary.BigEndian.AppendUint64([]byte{byte(protocol.SelectionSigning)}, 1), 0)
				row, err := db.Get(key)
				if err != nil {
					t.Fatal(err)
				}
				row[0] ^= 1
				if err := db.Put(key, row); err != nil {
					t.Fatal(err)
				}
			} else if tc.clearRecovery {
				key := append(binary.BigEndian.AppendUint64([]byte{byte(protocol.ResultSigning)}, 1), 0)
				row, err := db.Get(key)
				if err != nil {
					t.Fatal(err)
				}
				sealed.Recovery = protocol.DeliveryRecovery{}
				changed, err := protocol.MarshalSSZ(sealed)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Put(key, append(row[:len(row)-len(materials)], changed...)); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := db.Delete(receivedDeliveryKey(1, tc.round)); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, dir, 1)
			if err := checkInstalledDecision(f.val, &sealed.Record); err != nil {
				t.Fatal("unrelated journal rejected import", err)
			}
			if err := checkInstalledDecision(v, &sealed.Record); !errors.Is(err, wantErr) {
				t.Error("accepted inconsistent local Result history", err)
			}
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) { t.Errorf("unexpected %s %s", p, stage) }
			raw, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{})
			if !errors.Is(err, wantErr) || !errors.Is(err, consensus.ErrSafetyHalt) || !f.n.Halted() || len(raw) != 0 || f.n.Head() != head {
				t.Fatal("unsafe sealed Result recovery", err)
			}
		})
	}
}

func TestSealedDeliveryCorruption(t *testing.T) {
	img := testgenesis.Approved(t)
	for _, damage := range []string{"candidate", "malformed envelope", "substituted proof", "extra witness", "frozen candidate"} {
		t.Run(damage, func(t *testing.T) {
			t.Parallel()
			f := newRequestNodes(t, img)
			offer := consensus.Offer{Signer: f.seq, Input: protocol.Quote{BidGwei: 1}}
			dir := t.TempDir()
			v := validatorSigner(t, dir, 1)
			defer func() { _ = v.Close() }()
			withWitness := damage == "substituted proof" || damage == "extra witness"
			installed := withWitness || damage == "frozen candidate"
			if withWitness {
				f.normal(f.creationTransactions(1, 1000)...)
				offer.Input.KeyReveals, offer.KeyRevealWitnesses = revealInputs(t, f.n.image.NetworkInstanceID(), f.creationReveals(1, 1))
			}
			if installed {
				raw, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{Offers: []consensus.Offer{offer}})
				if err != nil {
					t.Fatal(err)
				}
				if err := f.replica.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
			} else {
				interruptResultReservation(t, f.n, nil, &f.clock, v, offer)
			}
			head := f.n.Head()
			h := head.H + 1
			header, materials, err := v.Intent(h, protocol.ResultSigning)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := rolesigner.DecodeResultMaterials(header, materials)
			if err != nil || sealed.Record.Header.Kind != uint8(protocol.Normal) {
				t.Fatal("wrong Result", err)
			}
			if err := checkInstalledDecision(v, &sealed.Record); err != nil {
				t.Fatal("intact receipt rejected", err)
			}
			if installed {
				if err := f.replica.CheckSigningHistory(v); err != nil {
					t.Fatal("intact witness history rejected", err)
				}
			}
			at, raw, err := v.ReceivedDelivery(h, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			if damage == "frozen candidate" {
				var input protocol.CandidateInput
				if err := protocol.UnmarshalSSZ(&input, sealed.Record.OriginalInput); err != nil {
					t.Fatal(err)
				}
				input.Transactions = append(input.Transactions, []byte{1})
				altered := *sealed
				altered.Record.OriginalInput, err = protocol.MarshalSSZ(&input)
				if err != nil {
					t.Fatal(err)
				}
				encoded, err := protocol.MarshalSSZ(&altered)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := rolesigner.DecodeResultMaterials(header, encoded); !errors.Is(err, storage.ErrConflictingSigningIntent) {
					t.Fatal("expected payload commitment mismatch", err)
				}
				key := append(binary.BigEndian.AppendUint64([]byte{byte(protocol.ResultSigning)}, h), 0)
				row, err := db.Get(key)
				if err != nil || !bytes.HasSuffix(row, materials) {
					t.Fatal("unexpected intent", err)
				}
				if err := db.Put(key, append(bytes.TrimSuffix(row, materials), encoded...)); err != nil {
					t.Fatal(err)
				}
			} else {
				delivery, err := protocol.DecodeCandidateDelivery(raw, sealed.Record.Winner.Descriptor)
				if err != nil {
					t.Fatal(err)
				}
				switch damage {
				case "candidate":
					delivery.OriginalInput[0] ^= 1
				case "extra witness":
					delivery.KeyRevealWitnesses = append(delivery.KeyRevealWitnesses, delivery.KeyRevealWitnesses[0])
				case "substituted proof":
					delivery.KeyRevealWitnesses[0].Proof[0] ^= 1
				}
				changed, err := protocol.MarshalSSZ(&delivery)
				if err != nil || damage != "extra witness" && len(changed) != len(raw) {
					t.Fatal("changed receipt length", err)
				}
				if damage == "malformed envelope" {
					changed[0] ^= 1
				}
				if err := db.Delete(receivedDeliveryKey(h, 0)); err != nil {
					t.Fatal(err)
				}
				if err := storage.StoreReceivedDelivery(db, h, 0, at, changed); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			v = validatorSigner(t, dir, 1)
			if err := checkInstalledDecision(v, &sealed.Record); !errors.Is(err, storage.ErrConflictingSigningIntent) {
				t.Error("incorrect receipt conflict classification", err)
			}
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) { t.Errorf("unexpected %s %s", p, stage) }
			result, err := f.n.ProduceBlock(t.Context(), &f.clock, v, Production{})
			if !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, consensus.ErrSafetyHalt) || !f.n.Halted() || len(result) != 0 || f.n.Head() != head {
				t.Error("unsafe recovery", err)
			}
			if damage == "candidate" && (err == nil || !strings.Contains(err.Error(), "unattributable delivery")) {
				t.Error("lost descriptor mismatch", err)
			}
			if installed {
				if err := f.replica.CheckSigningHistory(v); !errors.Is(err, storage.ErrConflictingSigningIntent) {
					t.Error("history accepted inconsistent journal", err)
				}
				// Isolate journal retirement from settlement verification.
				a := rolesigner.SigningRetirement{NetworkInstanceID: sealed.Record.Open.NetworkInstanceID, KeyID: common.Hash(sealed.Record.Open.ValidatorKeyID), Through: h, LastBlockID: f.replica.Head().BlockID, AcceptedID: common.Hash{1}}
				err := v.ReconcileBatch(1, a, f.replica.signingReplay, func(rolesigner.SigningRetirement) error { return nil }, func() error { return nil })
				if !errors.Is(err, storage.ErrConflictingSigningIntent) || v.RetiredThrough() != 0 {
					t.Error("retired inconsistent journal", err)
				}
			}
		})
	}
}

func checkInstalledDecision(s *rolesigner.Signer, r *protocol.Record) error {
	_, err := s.CheckInstalledDecision(protocol.SnapshotSignedRecord(r))
	return err
}
