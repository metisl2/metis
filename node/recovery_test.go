package node

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

// A restart after an interrupted notice must recover exactly the same signed
// notice and selected candidate, even if the caller supplies a different quote.
func TestInterruptedRecovery(t *testing.T) {
	t.Parallel()

	const exitCode = 72
	const childDir = "METIS_NOTICE_CRASH_DIR"
	img := testgenesis.Approved(t)
	drive := func(t *testing.T, dir string, resume bool, crash string) []byte {
		n, err := OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := n.Close(); err != nil {
				t.Error(err)
			}
		}()
		v := validatorSigner(t, filepath.Join(dir, "validator"), 1)
		s := sequencerSigner(t, filepath.Join(dir, "sequencer"), 2)
		defer func() {
			if err := errors.Join(v.Close(), s.Close()); err != nil {
				t.Error(err)
			}
		}()
		clock := testClock(n.Head().Time)
		outage := errors.New("delivery unavailable")
		disconnected := func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{}, outage
		}
		offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 20}, Deliver: disconnected}
		if !resume {
			if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
				t.Fatalf("unavailable delivery: %v", err)
			}
		}
		clock = testClock(n.head.Time + 12)
		offer.Deliver = nil
		if resume {
			offer.Input = protocol.Quote{BidGwei: 50}
		}
		if resume && crash == "signature" {
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.NoticeSigning && stage == "signed" {
					t.Fatal("re-signed stored recovery notice")
				}
			}
		} else if !resume && crash != "" {
			v.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
				if p == protocol.NoticeSigning && stage == crash {
					os.Exit(exitCode)
				}
			}
		}
		data, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{offer}})
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(data)
		if err != nil {
			t.Fatal(err)
		}
		if r.Decision.DecisionWindowStart <= r.Selection.RevealDeadline+protocol.NoticeLeadSeconds || r.Winner.Bid.Amount != 20 || r.Header.Kind != uint8(protocol.Normal) {
			t.Fatal("lost original responsibility")
		}
		if err = n.Import(t.Context(), data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	if dir := os.Getenv(childDir); dir != "" {
		drive(t, dir, false, os.Getenv("METIS_NOTICE_CRASH_STAGE"))
		t.Fatal("crash point not reached")
	}
	baseline := t.TempDir()
	if err := img.Install(baseline); err != nil {
		t.Fatal(err)
	}
	want := drive(t, baseline, false, "")
	for _, stage := range []string{"intent", "signed", "signature"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := img.Install(dir); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInterruptedRecovery$")
			cmd.Env = append(os.Environ(), childDir+"="+dir, "METIS_NOTICE_CRASH_STAGE="+stage)
			out, err := cmd.CombinedOutput()
			var x *exec.ExitError
			if !errors.As(err, &x) || x.ExitCode() != exitCode {
				t.Fatalf("did not stop at %s: %v %s", stage, err, out)
			}
			if !bytes.Equal(want, drive(t, dir, true, stage)) {
				t.Fatal("recovery changed signed history")
			}
		})
	}
}

func TestInterruptedConsensusOnlyInstall(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	for _, height := range []uint64{2, 3, 5} {
		h := strconv.FormatUint(height, 10)
		for _, stage := range []string{"prepare", "consensus", "published"} {
			t.Run(h+"/"+stage, func(t *testing.T) {
				t.Parallel()
				// The witness verifier has an independent Genesis. Let its history
				// indexes initialize while the crashing producer builds the prefix.
				parent := installed(t, t.TempDir(), img)
				defer func() {
					if err := parent.Close(); err != nil {
						t.Error(err)
					}
				}()
				dir := t.TempDir()
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMixedHistory$")
				// os.Exit bypasses the child's cleanup for its replica and signers.
				cmd.Env = append(os.Environ(),
					"TMPDIR="+t.TempDir(),
					"METIS_MIXED_HISTORY=", "METIS_MIXED_SIGNER_DIR=",
					"METIS_MIXED_CRASH_DIR="+dir,
					"METIS_MIXED_CRASH_HEIGHT="+h,
					"METIS_MIXED_CRASH_STAGE="+stage,
				)
				out, err := cmd.CombinedOutput()
				var x *exec.ExitError
				if !errors.As(err, &x) || x.ExitCode() != 73 {
					t.Fatalf("CL-only crash: %v %s", err, out)
				}
				raw, head := inspectInstall(t, img, dir, stage, height, nil)
				n := openReadOnlyExecution(t, dir, img)
				defer func() {
					if err := n.Close(); err != nil {
						t.Error(err)
					}
				}()
				for h := uint64(1); h < height; h++ {
					prior, _, err := n.Export(h)
					if err != nil {
						t.Fatal(err)
					}
					if err := parent.Import(t.Context(), prior); err != nil {
						t.Fatal(err)
					}
				}
				record, w, err := n.Export(height)
				if err != nil || !bytes.Equal(record, raw) {
					t.Fatal("recovery changed record", err)
				}
				got, err := parent.VerifyWitness(t.Context(), raw, w)
				if err != nil || got != head || n.Head() != head || head.E != parent.head.E || head.ExecutionHash != parent.head.ExecutionHash || head.ExecutionRoot != parent.head.ExecutionRoot {
					t.Fatal("recovered CL-only witness or execution anchor differs", err)
				}
				checkFunds := func() {
					t.Helper()
					if height == 2 {
						want := parent.native.Custody
						want.BidBalanceGwei -= 100
						want.PendingPenaltyGwei += 100
						if n.native.Members[1].JailUntil != head.Time+n.native.JailSeconds || n.native.Custody != want || n.native.Members[1].BidBalanceGwei != parent.native.Members[1].BidBalanceGwei-100 || n.native.Members[1].ActiveGwei != parent.native.Members[1].ActiveGwei {
							t.Fatal("NO_REVEAL jail or funds differ")
						}
					} else {
						want := parent.native.Custody
						want.BondGwei -= 105
						want.BidBalanceGwei -= 15
						want.PendingPenaltyGwei += 120
						member := uint64(0)
						if height == 5 {
							member = 1
						}
						m := n.native.Members[member]
						if n.native.Custody != want || m.ActiveGwei != parent.native.Members[member].ActiveGwei-105 || m.BidBalanceGwei != parent.native.Members[member].BidBalanceGwei-15 || !m.SlashRestricted {
							t.Fatal("INVALID_PAYLOAD penalty differs")
						}
					}
				}
				checkFunds()
				if err := n.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
				checkFunds()
				if pending, err := n.cl.Has([]byte(storage.PendingRecordKey)); err != nil || pending || n.Head() != head {
					t.Fatal("CL-only publication incomplete", err)
				}
			})
		}
	}
}

func TestSuccessiveRecoveryRounds(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	dir := t.TempDir()
	n := installed(t, dir, img)
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	val := validatorSigner(t, t.TempDir(), 1)
	s := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := errors.Join(val.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(n.head.Time)
	offer := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 10}}
	outage := errors.New("service interruption")
	var rounds []uint64
	var original protocol.SignedSelection
	var aWindow uint64
	notices := make(map[uint64]protocol.PublicAuction)
	publish := func(a protocol.PublicAuction) {
		if a.Recovery.Notice != nil {
			notices[a.Recovery.RecoveryRound] = a
		}
	}
	offer.Deliver = func(_ context.Context, selected protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
		if len(rounds) == 0 {
			original = selected
		} else if selected.Selection != original.Selection || !bytes.Equal(selected.Signature, original.Signature) {
			t.Fatal("recovery changed the selected bid or original deadline")
		}
		rounds = append(rounds, d.RecoveryRound)
		aWindow = d.WindowStart(selected.Selection)
		return consensus.Delivery{}, outage
	}
	for _, elapsed := range []uint64{0, 10, 0, 10} {
		clock += testClock(elapsed)
		if len(rounds) == 3 {
			// Restart with the original winner still disconnected. Its last
			// signed Notice must remain queryable while the next round waits.
			var published uint64
			publish = func(a protocol.PublicAuction) {
				published = a.Recovery.RecoveryRound
				if a.Recovery.Notice != nil {
					notices[published] = a
				}
			}
			if _, err := n.ProduceBlock(t.Context(), &clock, val, Production{OnPublicAuction: publish}); err == nil || published != 1 {
				t.Fatal("recovery lost the published last authorization", published, err)
			}
		}
		if _, err := n.ProduceBlock(t.Context(), &clock, val, Production{OnPublicAuction: publish, Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
			t.Fatal(err)
		}
	}
	if !slices.Equal(rounds, []uint64{0, 1, 1, 2}) {
		t.Fatal("unexpected recovery authorization", rounds)
	}
	offer.Deliver = nil
	data, err := n.ProduceBlock(t.Context(), &clock, val, Production{OnPublicAuction: publish, Offers: []consensus.Offer{offer}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision.DecisionWindowStart != aWindow || r.Open.Attempt != 1 || r.Selection != original.Selection || r.Header.Kind != uint8(protocol.Normal) {
		t.Fatal("replaced selected attempt or result kind")
	}
	clock += 50
	again, err := n.ProduceBlock(t.Context(), &clock, val, Production{OnPublicAuction: publish})
	if err != nil || !bytes.Equal(again, data) {
		t.Fatal("sealed result superseded", err)
	}
	first := notices[1]
	if next, err := n.ReplaySigned(t.Context(), storage.SignedReplay{Record: data}, nil, nil, &first, nil); err != nil || next.Header != r.Header {
		t.Fatal("observer required the missing final Notice", err)
	}
	for range 2 {
		final := notices[2]
		if final.Recovery.Notice == nil {
			t.Fatal("missing final live Notice")
		}
		if err := n.ObserveInstalledAuction(&final); err != nil || n.Halted() {
			t.Fatalf("duplicate final Notice conflicted with Result: %v", err)
		}
	}
	if err = n.Import(t.Context(), data); err != nil {
		t.Fatal(err)
	}
	// Use the complete proof and replay data. After a restart the latest
	// authorization may be durable even if the public observation was not.
	verifier, proof, load := installedTestRange(t, n, 1, 1)
	later := notices[2]
	delayed, err := protocol.NewRecoveryNotice(r.Open, r.Selection, 2, later.Recovery.Notice.Notice.NoticeTime+1)
	if err != nil {
		t.Fatal(err)
	}
	later.Recovery.Notice = &protocol.SignedRecoveryNotice{Notice: delayed, OriginalHeightValidatorSignature: auctionTestSignature(t, val, protocol.NoticeSigning, &delayed)}
	for _, tc := range []struct {
		name    string
		auction protocol.PublicAuction
		halt    bool
	}{
		{"earlier", first, false},
		{"same", notices[2], false},
		{"later", later, true},
	} {
		for _, path := range []string{"observed", "authorization only"} {
			t.Run("proof/"+path+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				dst := installed(t, dir, img)
				if path == "observed" {
					if err := dst.ObservePublicAuction(nil, &tc.auction); err != nil {
						t.Fatal(err)
					}
				} else {
					parent, err := dst.SourceInput(dst.source.parentRoot)
					if err != nil {
						t.Fatal(err)
					}
					if err := dst.auction().ObservePublicAuction(nil, &tc.auction, parent); err != nil {
						t.Fatal(err)
					}
					if _, err := dst.rememberPublicNotice(&tc.auction); err != nil {
						t.Fatal(err)
					}
				}
				if err := dst.Close(); err != nil {
					t.Fatal(err)
				}
				dst, err := OpenNode(dir, img)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = dst.Close() }()
				observed, err := storage.ReadObservedAuction(dst.cl, img.Schedule)
				if err != nil || (observed != nil) != (path == "observed") {
					t.Fatal("unexpected public observation", err)
				}
				err = dst.InstallSignatureRange(t.Context(), verifier, &proof, load)
				if !tc.halt {
					if err != nil || dst.Halted() || dst.Head() != n.Head() {
						t.Fatal("rejected compatible delivery window", err)
					}
					return
				}
				if !errors.Is(err, consensus.ErrSafetyHalt) || !dst.Halted() || dst.Head() != r.Open.Parent {
					t.Fatal("ignored later signed authorization", err)
				}
				if err := dst.Close(); err != nil {
					t.Fatal(err)
				}
				dst, err = OpenNode(dir, img)
				if err != nil {
					t.Fatal(err)
				}
				evidence, err := storage.ReadConflictEvidence(dst.cl)
				if err != nil || len(evidence) == 0 || !dst.Halted() || dst.Head() != r.Open.Parent {
					t.Fatal("lost authorization conflict on restart", err)
				}
			})
		}
	}
	alternate := first
	changed, err := protocol.NewRecoveryNotice(r.Open, r.Selection, 1, first.Recovery.Notice.Notice.NoticeTime+1)
	if err != nil || !protocol.CompatibleDecisionWindow(r.Open, changed.WindowStart, r.Decision.DecisionWindowStart) {
		t.Fatal("alternate Notice must be individually compatible with Result", err)
	}
	sig := auctionTestSignature(t, val, protocol.NoticeSigning, &changed)
	alternate.Recovery.Notice = &protocol.SignedRecoveryNotice{Notice: changed, OriginalHeightValidatorSignature: sig}
	t.Run("conflicting old round after restart", func(t *testing.T) {
		for _, firstBeforeResult := range []bool{false, true} {
			dir := t.TempDir()
			replica := installed(t, dir, img)
			if firstBeforeResult {
				if err := replica.ObservePublicAuction(nil, &first); err != nil {
					t.Fatal(err)
				}
			}
			if err := replica.Import(t.Context(), data); err != nil {
				t.Fatal(err)
			}
			if !firstBeforeResult {
				if err := replica.ObserveInstalledAuction(&first); err != nil {
					t.Fatal(err)
				}
			}
			if err := replica.Close(); err != nil {
				t.Fatal(err)
			}
			replica, err := OpenNode(dir, img)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = replica.Close() }()
			if err := replica.ObserveInstalledAuction(&alternate); !errors.Is(err, consensus.ErrSafetyHalt) || !replica.Halted() {
				t.Fatalf("same-round equivocation after Result (first observed before Result: %t): %v", firstBeforeResult, err)
			}
		}
	})
	if path := os.Getenv("METIS_MIXED_HISTORY"); path != "" {
		header, err := rlp.EncodeToBytes(n.CurrentHeader())
		if err != nil {
			t.Fatal(err)
		}
		_, witness, err := n.Export(r.Header.Height)
		if err != nil {
			t.Fatal(err)
		}
		for name, bytes := range map[string][]byte{"round-2-normal.witness.rlp": witness, "round-2-normal.header.rlp": header} {
			if err := os.WriteFile(filepath.Join(path, name), bytes, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(path, "round-2-normal.ssz"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.ObserveInstalledAuction(&alternate); !errors.Is(err, consensus.ErrSafetyHalt) || !n.Halted() {
		t.Fatal("locally signed first Notice was lost at installation", err)
	}
}

func TestImportedHistoryConflictsWithSigner(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	signerA := validatorSigner(t, t.TempDir(), 1)
	signerB := validatorSigner(t, t.TempDir(), 1)
	seq := sequencerSigner(t, t.TempDir(), 2)
	forkSeq := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := errors.Join(signerA.Close(), signerB.Close(), seq.Close(), forkSeq.Close()); err != nil {
			t.Error(err)
		}
	}()
	// Only the returning signer brings evidence of the first Selection to n.
	original := installed(t, t.TempDir(), img)
	dir := t.TempDir()
	n := installed(t, dir, img)
	defer func() {
		if err := errors.Join(original.Close(), n.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(original.head.Time)
	first, err := original.Produce(t.Context(), &clock, signerA, seq, protocol.Quote{BidGwei: 10})
	if err != nil {
		t.Fatal(err)
	}
	clock = testClock(n.head.Time)
	fork, err := n.Produce(t.Context(), &clock, signerB, forkSeq, protocol.Quote{BidGwei: 20})
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), fork); err != nil {
		t.Fatal(err)
	}
	if _, err = n.Produce(t.Context(), &clock, signerA, seq, protocol.Quote{BidGwei: 1}); !errors.Is(err, consensus.ErrSafetyHalt) ||
		errors.Is(err, consensus.ErrSelectionRecovery) || !n.Halted() || !strings.Contains(err.Error(), "installed history conflicts with METIS_SELECTION_SIGN intent at height 1") {
		t.Fatalf("conflicting installed history: %v", err)
	}
	open, _, err := signerA.Intent(2, protocol.OpenSigning, protocol.FirstAttempt)
	if err != nil || open != nil {
		t.Fatal("opened a new height after conflict")
	}
	retained := n.Head()
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	local, err := protocol.DecodeRecord(first)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := storage.ReadConflictEvidence(n.cl)
	if err != nil || !n.Halted() || n.Head() != retained || !bytes.Contains(evidence, local.Signature) {
		t.Fatal("restart lost confirmed signer conflict or original head", err)
	}
	if installed, _, err := n.Export(retained.H); err != nil || !bytes.Equal(installed, fork) {
		t.Fatal("lost installed history after signer conflict", err)
	}
}

func TestBidDeadlineAndAttemptRestart(t *testing.T) {
	t.Parallel()

	img := testgenesis.Approved(t)
	n := installed(t, t.TempDir(), img)
	defer func() {
		if err := n.Close(); err != nil {
			t.Error(err)
		}
	}()
	dir := t.TempDir()
	v := validatorSigner(t, dir, 1)
	s := sequencerSigner(t, t.TempDir(), 2)
	defer func() {
		if err := errors.Join(v.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	}()
	clock := testClock(n.head.Time)
	ordinary := consensus.Offer{Index: 0, Signer: s, Input: protocol.Quote{BidGwei: 10}}
	var first protocol.Open
	var oldBid protocol.SignedBid
	afterSelection := true
	delayed := consensus.Offer{Index: 0, Submit: func(ctx context.Context, o protocol.Open, sig protocol.NativeSignature) (protocol.SignedBid, error) {
		r := protocol.AuctionRecord{Open: o, OpenSignature: sig}
		if err := n.auction().SignBid(ctx, &clock, s, &r, 0, protocol.Quote{BidGwei: 20}); err != nil {
			t.Fatal(err)
		}
		packet := r.Winner
		id, err := o.AuctionID()
		if err != nil {
			t.Fatal(err)
		}
		if err := n.round().ValidateEntry(&o, id, packet); err != nil {
			t.Fatalf("late packet was invalid before receipt: %v", err)
		}
		if afterSelection {
			first, oldBid = o, packet
			clock = testClock(o.SelectionDeadline + 1)
		} else {
			clock = testClock(o.BidDeadline + 1)
		}
		return packet, nil
	}}
	if _, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{ordinary, delayed}}); !errors.Is(err, rolesigner.ErrAttemptClosed) {
		t.Fatal("signed outside selection deadline", err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	v = validatorSigner(t, dir, 1)
	afterSelection = false
	stale := consensus.Offer{Index: 0, Submit: func(_ context.Context, o protocol.Open, _ protocol.NativeSignature) (protocol.SignedBid, error) {
		id, err := o.AuctionID()
		if err != nil {
			t.Fatal(err)
		}
		if id == oldBid.Bid.AuctionID || o.Parent != first.Parent {
			t.Fatal("retry did not preserve the height context and start a distinct auction")
		}
		if err := n.round().ValidateEntry(&o, id, oldBid); err == nil || err.Error() != "bid commitment mismatch" {
			t.Fatalf("old attempt bid: %v", err)
		}
		return oldBid, nil
	}}
	data, err := n.ProduceBlock(t.Context(), &clock, v, Production{Offers: []consensus.Offer{ordinary, stale, delayed}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(data)
	if err != nil {
		t.Fatal(err)
	}
	if r.Open.Attempt != 2 || r.Winner.Bid.Amount != 10 || r.Header.Height != 1 {
		t.Fatal("late bid or reused attempt")
	}
}

func TestSuccessiveCLOnlyRecoveryRounds(t *testing.T) {
	t.Parallel()
	img := testgenesis.Approved(t)
	for _, tc := range []struct {
		name string
		kind protocol.CommitResult
	}{
		{"no reveal", protocol.NoReveal},
		{"invalid payload", protocol.InvalidPayload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRequestNodes(t, img)
			offer := consensus.Offer{Index: 0, Signer: f.seq, Input: protocol.Quote{BidGwei: 2}}
			if tc.kind == protocol.InvalidPayload {
				offer = malformedResourceOffer(f, []byte{0xff})
			} else {
				offer.Deliver = func(ctx context.Context, _ protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
					return consensus.Delivery{WindowClosed: true}, f.clock.WaitUntil(ctx, d.Notice.Notice.RevealDeadline)
				}
			}
			deliver := offer.Deliver
			outage := errors.New("interrupted delivery")
			var expectedStart uint64
			var latest uint64
			offer.Deliver = func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
				return consensus.Delivery{}, outage
			}
			for range 2 {
				if _, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: []consensus.Offer{offer}}); !errors.Is(err, outage) {
					t.Fatal("delivery interruption did not defer judgment", err)
				}
				f.clock += 10
			}
			offer.Deliver = func(ctx context.Context, selection protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
				latest, expectedStart = d.RecoveryRound, d.WindowStart(selection.Selection)
				return deliver(ctx, selection, d)
			}
			raw, err := f.n.ProduceBlock(t.Context(), &f.clock, f.val, Production{Offers: []consensus.Offer{offer}})
			if err != nil {
				t.Fatal(err)
			}
			r, err := protocol.DecodeRecord(raw)
			if err != nil {
				t.Fatal(err)
			}
			if latest != 2 || r.Decision.DecisionWindowStart != expectedStart || r.Header.Kind != uint8(tc.kind) {
				t.Fatalf("incorrect decision at round %d, window %d, kind %d", latest, r.Decision.DecisionWindowStart, r.Header.Kind)
			}
			unsigned, err := r.ReplayInputs()
			if err != nil {
				t.Fatal(err)
			}
			unsignedResult, err := f.replica.round().ReplayConditional(t.Context(), &unsigned)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.replica.Import(t.Context(), raw); err != nil || f.replica.Head() != unsignedResult.Head || f.replica.Head().E != r.Open.Parent.E {
				t.Fatal("signed and unsigned decisions differed or changed the execution anchor", err)
			}
		})
	}
}
