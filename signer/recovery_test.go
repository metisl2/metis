package signer_test

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

type interruptedKey struct {
	*signing.LocalKey
	calls int
}

var errLost = errors.New("signature response lost")

func (k *interruptedKey) SignDigest(ctx context.Context, a signing.Algorithm, d common.Hash) ([]byte, error) {
	k.calls++
	sig, err := k.LocalKey.SignDigest(ctx, a, d)
	if err == nil && k.calls == 1 {
		return nil, errLost
	}
	return sig, err
}

type clock uint64

func (c clock) Now() uint64 { return uint64(c) }

func TestBidScheduleRecovery(t *testing.T) {
	plan, err := protocol.NewSchedule(1, 990, []protocol.ProtocolUpgrade{{Timestamp: 1000, Version: 2}},
		protocol.RuleTransition{From: 1, To: 2, Rules: protocol.V1Rules()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		first       uint64
		interrupted bool
	}{
		{"compatible", 999, false},
		{"signed conflict", 1000, false},
		{"reserved conflict", 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			operator := testkeys.Key{Private: key}
			backend := &interruptedKey{LocalKey: operator.Backend()}
			if !tc.interrupted {
				backend.calls = 1
			}
			dir := t.TempDir()
			openSigner := func(schedule protocol.Schedule) *signer.Signer {
				s, err := signer.Open(dir, backend, operator.PublicKey(), l1source.ArchivedFacts{}, schedule)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			parent := protocol.Head{BlockID: common.Hash{1}, Time: 995}
			first := protocol.Open{NetworkInstanceID: common.Hash{2}, Parent: parent, Height: 1, Attempt: 1, ProtocolVersion: 1,
				ExecutionTime: tc.first, OpenTime: tc.first, BidDeadline: tc.first + 2, PublicationPlan: common.Hash{3}}
			publicPlan, delivery := []byte("original public plan"), []byte("original candidate")
			sign := func(s *signer.Signer, o protocol.Open, amount uint64) (protocol.NativeSignature, error) {
				id, err := o.AuctionID()
				if err != nil {
					t.Fatal(err)
				}
				bid := protocol.Bid{AuctionID: id, SequencerKeyID: operator.PublicKey().ID(protocol.NetworkInstanceID(o.NetworkInstanceID)), Amount: amount}
				return s.SignBid(t.Context(), &o, publicPlan, &bid, delivery, clock(o.OpenTime))
			}
			s := openSigner(testkeys.Schedule)
			sig, err := sign(s, first, 1)
			if tc.interrupted && !errors.Is(err, errLost) || !tc.interrupted && err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			calls := backend.calls
			s = openSigner(plan)
			defer func() { _ = s.Close() }()
			if err := s.CheckBidOpen(&first, publicPlan); err != nil || !errors.Is(s.CheckBidOpen(&first, []byte("changed plan")), storage.ErrConflictingSigningIntent) {
				t.Fatal("lost original Bid Open or plan", err)
			}
			retry := first
			retry.Attempt, retry.ProtocolVersion = 2, 2
			retry.OpenTime, retry.ExecutionTime, retry.BidDeadline = 1005, 1005, 1007
			if tc.first >= 1000 {
				if _, err := sign(s, retry, 2); !errors.Is(err, storage.ErrConflictingSigningIntent) || backend.calls != calls {
					t.Fatalf("direct signing bypassed original Bid conflict: %v", err)
				}
			}
			checkErr := s.CheckHistory(parent, nil, nil, nil)
			if tc.first < 1000 {
				if checkErr != nil {
					t.Fatal(checkErr)
				}
				if replay, err := sign(s, first, 1); err != nil || !bytes.Equal(replay, sig) || backend.calls != calls {
					t.Fatalf("lost original V1 signature: %v", err)
				}
				publicPlan[0] ^= 1
				if _, err := sign(s, first, 2); !errors.Is(err, storage.ErrConflictingSigningIntent) || backend.calls != calls {
					t.Fatalf("new quote changed the original plan: %v", err)
				}
				publicPlan[0] ^= 1
				if _, err := sign(s, first, 2); err != nil || backend.calls != calls+1 {
					t.Fatalf("rejected original Attempt's higher quote: %v", err)
				}
				if _, err := sign(s, retry, 2); err != nil || backend.calls != calls+2 {
					t.Fatalf("rejected V2 retry: %v", err)
				}
				return
			}
			if _, err := sign(s, retry, 2); !errors.Is(err, storage.ErrConflictingSigningIntent) || backend.calls != calls {
				t.Fatalf("new Attempt bypassed V1 Bid conflict: check=%v sign=%v dispatches=%d", checkErr, err, backend.calls-calls)
			}
			if !errors.Is(checkErr, storage.ErrConflictingSigningIntent) || !strings.Contains(checkErr.Error(), "H=1 Attempt=1 T_exec=1000 signed V1 scheduled V2") {
				t.Fatalf("missing original Bid conflict details: %v", checkErr)
			}
			if _, saved, err := s.Intent(1, protocol.BidSigning, 1, 1); err != nil || !bytes.Equal(saved, delivery) {
				t.Fatalf("original delivery unavailable: %v", err)
			}
		})
	}
}

func TestInterruptedBid(t *testing.T) {
	for _, tc := range []struct {
		name   string
		amount uint64
	}{{"zero", 0}, {"positive", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			backend := &interruptedKey{LocalKey: (testkeys.Key{Private: key}).Backend()}
			dir := t.TempDir()
			open := func() *signer.Signer {
				s, err := signer.Open(dir, backend, (testkeys.Key{Private: key}).PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := open()
			o := protocol.Open{ProtocolVersion: testkeys.Version, Height: 1, Attempt: 1, BidDeadline: 10}
			id, err := o.AuctionID()
			if err != nil {
				t.Fatal(err)
			}
			b := protocol.Bid{Amount: tc.amount, AuctionID: id}
			materials := []byte("original bid input")
			if _, err := s.SignBid(t.Context(), &o, nil, &b, materials, clock(9)); !errors.Is(err, errLost) {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			replacement, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			other := &interruptedKey{LocalKey: (testkeys.Key{Private: replacement}).Backend()}
			changed, err := signer.Open(dir, other, (testkeys.Key{Private: replacement}).PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := changed.SignBid(t.Context(), &o, nil, &b, materials, clock(9)); err == nil || err.Error() != "conflicting durable signing intent" || other.calls != 0 {
				t.Fatalf("reserved request reissued under a different key: %v", err)
			}
			if err := changed.Close(); err != nil {
				t.Fatal(err)
			}
			s = open()
			defer func() { _ = s.Close() }()
			conflict := b
			conflict.SequencerIndex++
			if _, err := s.SignBid(t.Context(), &o, nil, &conflict, materials, clock(9)); err == nil || err.Error() != "conflicting durable signing intent" {
				t.Fatalf("conflicting retry: %v", err)
			}
			sig, err := s.SignBid(t.Context(), &o, nil, &b, materials, clock(10))
			if err != nil {
				t.Fatal(err)
			}
			if err := protocol.VerifySignature(protocol.SignaturePolicyFor(o.ProtocolVersion), protocol.BidSigning, &b, sig, testkeys.Key{Private: key}.PublicKey()); err != nil {
				t.Fatal(err)
			}
			got, err := s.SignBid(t.Context(), &o, nil, &b, []byte("different retransmission materials"), clock(11))
			if err != nil || !bytes.Equal(got, sig) || backend.calls != 2 {
				t.Fatalf("saved response differs or backend dispatched again: calls=%d err=%v", backend.calls, err)
			}
			_, firstMaterials, err := s.Intent(o.Height, protocol.BidSigning, o.Attempt, b.Amount)
			if err != nil || string(firstMaterials) != string(materials) {
				t.Fatalf("retry replaced original recovery materials: %q %v", firstMaterials, err)
			}
		})
	}
}

// The operator cannot infer when a remote signing request completed from a late response.
type delayedKey struct {
	*signing.LocalKey
	now   uint64
	calls int
}

func (k *delayedKey) EndOfSecond(at uint64) time.Time {
	return time.Unix(int64(at)+1, 0)
}
func (k *delayedKey) Now() uint64 { return k.now }
func (k *delayedKey) SignDigest(ctx context.Context, a signing.Algorithm, d common.Hash) ([]byte, error) {
	k.calls++
	deadline, ok := ctx.Deadline()
	if !ok || !deadline.Equal(k.EndOfSecond(k.now)) {
		return nil, errors.New("missing transport deadline")
	}
	k.now++
	return k.LocalKey.SignDigest(ctx, a, d)
}

func TestLateSelectionResponse(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	backend := &delayedKey{now: uint64(time.Now().Add(time.Hour).Unix())}
	backend.LocalKey = (testkeys.Key{Private: key}).Backend()
	dir := t.TempDir()
	open := func() *signer.Signer {
		s, err := signer.Open(dir, backend, (testkeys.Key{Private: key}).PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	r, materials := prepareSelection(t, dir, testkeys.Key{Private: key}, backend.now)
	o, sel := r.Open, r.Selection
	for _, stage := range []string{"initial response", "restart"} {
		s := open()
		sig, _, err := s.SignSelection(t.Context(), &o, &sel, materials, backend)
		if err == nil || err.Error() != protocol.SelectionSigning.String()+" signing deadline passed" || len(sig) != 0 {
			t.Fatalf("%s: accepted late selection: %v", stage, err)
		}
		attempt, err := s.ActiveAttempt(o.Height, o.Attempt)
		if err != nil || attempt != o.Attempt || backend.calls != 1 {
			t.Fatalf("%s: attempt %d, signing calls %d, error %v", stage, attempt, backend.calls, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenOperatorMismatch(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if s, err := signer.Open(t.TempDir(), (testkeys.Key{Private: key}).Backend(), (testkeys.Key{Private: other}).PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule); err == nil {
		_ = s.Close()
		t.Fatal("opened mismatched operator")
	} else if err.Error() != "signing backend does not match operator public key" {
		t.Fatal(err)
	}
}

func TestL1ConflictGuardStopsInFlightAuction(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	backend := &interruptedKey{LocalKey: (testkeys.Key{Private: key}).Backend(), calls: 1}
	s, err := signer.Open(t.TempDir(), backend, (testkeys.Key{Private: key}).PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	halt := false
	s.SigningGuard = func() error {
		if halt {
			return l1source.ErrFinalityConflict
		}
		return nil
	}
	open := protocol.Open{ProtocolVersion: testkeys.Version, Height: 1, Attempt: 1, ValidatorKeyID: s.Key().ID(protocol.NetworkInstanceID{}), BidDeadline: 8, SelectionDeadline: 10, RevealWindow: 2}
	completeIntake(t, s, open)
	r := selectionRecord(t, open, 9)
	s.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.SelectionSigning && stage == "intent" {
			halt = true
		}
	}
	if _, _, err := s.SignSelection(t.Context(), &open, &r.Selection, selectionBytes(t, r), clock(9)); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("selection after conflict: %v", err)
	}
	if _, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(&protocol.Record{Header: protocol.ResultHeader{Height: open.Height}}), 0); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("result after conflict: %v", err)
	}
	if backend.calls != 2 {
		t.Fatalf("unexpected dispatch after opening the auction: calls=%d", backend.calls)
	}
}

type notifyingKey struct {
	*signing.LocalKey
	beforeResponse func()
}

func (k notifyingKey) SignDigest(ctx context.Context, a signing.Algorithm, digest common.Hash) ([]byte, error) {
	sig, err := k.LocalKey.SignDigest(ctx, a, digest)
	k.beforeResponse()
	return sig, err
}

func TestL1ConflictSuppressesSignatureReturnedByBackend(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	local := testkeys.Key{Private: key}
	dir := t.TempDir()
	r := sealSelectionForResult(t, dir, local, true, nil)
	halt := false
	backend := notifyingKey{local.Backend(), func() { halt = true }}
	s, err := signer.Open(dir, backend, local.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	s.SigningGuard = func() error {
		if halt {
			return l1source.ErrFinalityConflict
		}
		return nil
	}
	if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); len(sig) != 0 || !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("backend result escaped the safety halt: sig=%x err=%v", sig, err)
	}
	if body, _, err := s.Intent(r.Header.Height, protocol.ResultSigning); body == nil || err != nil {
		t.Fatalf("backend request must retain its reserved intent: %v", err)
	}
}

type remoteKey struct {
	*signing.LocalKey
	calls int
	reply func([]byte) ([]byte, error)
}

func (r *remoteKey) Deterministic() bool { return false }

func (r *remoteKey) SignDigest(ctx context.Context, a signing.Algorithm, digest common.Hash) ([]byte, error) {
	r.calls++
	sig, err := r.LocalKey.SignDigest(ctx, a, digest)
	if err == nil && r.reply != nil {
		return r.reply(sig)
	}
	return sig, err
}

func TestRemoteSigningRecovery(t *testing.T) {
	fixture, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: fixture}
	for _, name := range []string{"before dispatch", "response lost", "response before fsync", "persisted", "explicit refusal", "late", "safety guard"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var r *protocol.Record
			var materials []byte
			if name == "late" {
				r, materials = prepareSelection(t, dir, key, 9)
			} else {
				r = sealSelectionForResult(t, dir, key, true, nil)
			}
			backend := &remoteKey{LocalKey: key.Backend()}
			open := func(k signing.Key) (*signer.Signer, error) {
				return signer.Open(dir, k, key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
			}
			s, err := open(backend)
			if err != nil {
				t.Fatal(err)
			}
			var first []byte
			var wantUnresolved bool
			switch name {
			case "before dispatch":
				checks := 0
				s.SigningGuard = func() error {
					checks++
					if checks == 3 {
						return context.Canceled
					}
					return nil
				}
				if _, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); !errors.Is(err, context.Canceled) || backend.calls != 0 {
					t.Fatal("dispatched after the guard stopped a marked request", err)
				}
			case "response lost":
				backend.reply = func([]byte) ([]byte, error) { return nil, errLost }
				if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); !errors.Is(err, signer.ErrSigningResponseUnknown) || !errors.Is(err, errLost) || len(sig) != 0 {
					t.Fatal("ambiguous signature was not fenced", err)
				}
				if err := s.ReconcileBatch(1, signer.SigningRetirement{}, nil, nil, func() error { return nil }); !errors.Is(err, signer.ErrSigningResponseUnknown) || s.RetiredThrough() != 0 {
					t.Fatal("retired with unresolved KMS response", err)
				}
				wantUnresolved = true
			case "response before fsync":
				s.OnSigningStage = func(_ protocol.SigningPurpose, stage string) {
					if stage == "signed" {
						panic(errLost)
					}
				}
				func() {
					defer func() {
						if got, ok := recover().(error); !ok || !errors.Is(got, errLost) {
							t.Fatal("did not stop before persisting the response")
						}
					}()
					_, _ = s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0)
				}()
				wantUnresolved = true
			case "persisted":
				backend.reply = func(sig []byte) ([]byte, error) {
					first = bytes.Clone(sig)
					return sig, nil
				}
				s.OnSigningStage = func(_ protocol.SigningPurpose, stage string) {
					if stage == "signature" {
						panic(errLost)
					}
				}
				func() {
					defer func() {
						if got, ok := recover().(error); !ok || !errors.Is(got, errLost) {
							t.Fatal("did not stop after persisting the response")
						}
					}()
					_, _ = s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0)
				}()
			case "explicit refusal":
				backend.reply = func([]byte) ([]byte, error) { return nil, signing.ErrSigningRefused }
				if _, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); !errors.Is(err, signing.ErrSigningRefused) || errors.Is(err, signer.ErrSigningResponseUnknown) {
					t.Fatal("definite refusal was treated as ambiguous", err)
				}
			case "late":
				clock := localClock(9)
				backend.reply = func(sig []byte) ([]byte, error) {
					clock++
					first = bytes.Clone(sig)
					return sig, nil
				}
				// This test only uses logical time. A real deadline is tested separately.
				if sig, _, err := s.SignSelection(t.Context(), &r.Open, &r.Selection, materials, &clock); !errors.Is(err, signer.ErrSigningResponseUnknown) || len(sig) != 0 {
					t.Fatal("late response was not withheld", err)
				}
				wantUnresolved = true
			case "safety guard":
				var halted bool
				s.SigningGuard = func() error {
					if halted {
						return l1source.ErrFinalityConflict
					}
					return nil
				}
				backend.reply = func(sig []byte) ([]byte, error) {
					halted = true
					first = bytes.Clone(sig)
					return sig, nil
				}
				if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); !errors.Is(err, signer.ErrSigningResponseUnknown) || !errors.Is(err, l1source.ErrFinalityConflict) || len(sig) != 0 {
					t.Fatal("response was not withheld on finality conflict", err)
				}
				wantUnresolved = true
			}
			calls := backend.calls
			if wantUnresolved {
				conflict := *r
				conflict.Header.Time++
				if _, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(&conflict), 0); !errors.Is(err, signer.ErrSigningResponseUnknown) {
					t.Fatal("unresolved response allowed a new signing obligation", err)
				}
				if err := s.CloseAttempt(1, 1); !errors.Is(err, signer.ErrSigningResponseUnknown) {
					t.Fatal("unresolved response allowed closing the attempt", err)
				}
				if _, err := s.SignPeerRecord(t.Context(), protocol.RolePeerRecord{}); !errors.Is(err, signer.ErrSigningResponseUnknown) {
					t.Fatal("unresolved response allowed role signing", err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if wantUnresolved {
				if reopened, err := open(key.Backend()); reopened != nil || !errors.Is(err, signer.ErrSigningResponseUnknown) || calls != 1 || backend.calls != calls {
					t.Fatal("restart or backend switch cleared the unresolved marker", err)
				}
				if name == "late" || name == "safety guard" {
					db, err := storage.OpenSignerJournal(dir)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = db.Close() }()
					raw, err := db.Get([]byte("pending-remote-signing"))
					if err != nil || len(first) != mldsa.MLDSA65SignatureSize || !bytes.HasSuffix(raw, first) {
						t.Fatal("original late response was not stored as evidence", err)
					}
				}
				return
			}
			backend.reply = nil
			s, err = open(backend)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			got, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0)
			if err != nil {
				t.Fatal(err)
			}
			if name == "persisted" {
				if !bytes.Equal(got, first) || backend.calls != calls {
					t.Fatal("recovery did not reuse the exact response")
				}
			} else if backend.calls != calls+1 {
				t.Fatal("a definitely unsigned intent could not complete")
			}
		})
	}
}

type localClock uint64

func (c *localClock) Now() uint64 { return uint64(*c) }

func TestUnsignedRemoteSelectionClosesAfterDeadline(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	for _, boundary := range []string{"service refusal", "before marking dispatch", "after marking dispatch"} {
		t.Run(boundary, func(t *testing.T) {
			backend := &remoteKey{LocalKey: key.Backend(), reply: func([]byte) ([]byte, error) {
				return nil, signing.ErrSigningRefused
			}}
			dir := t.TempDir()
			open := func() *signer.Signer {
				t.Helper()
				s, err := signer.Open(dir, backend, key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			r, frozen := prepareSelection(t, dir, key, 10)
			o, selection := r.Open, r.Selection
			s := open()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want, dispatches := signing.ErrSigningRefused, 1
			switch boundary {
			case "before marking dispatch":
				want, dispatches = context.Canceled, 0
				s.OnSigningStage = func(_ protocol.SigningPurpose, stage string) {
					if stage == "intent" {
						cancel()
					}
				}
			case "after marking dispatch":
				want, dispatches = context.Canceled, 0
				checks := 0
				s.SigningGuard = func() error {
					checks++
					if checks == 3 {
						cancel()
						return ctx.Err()
					}
					return nil
				}
			}
			if _, _, err := s.SignSelection(ctx, &o, &selection, frozen, clock(10)); !errors.Is(err, want) {
				t.Fatalf("expected a definite unsigned Selection: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = open()
			defer func() { _ = s.Close() }()
			if _, materials, err := s.Intent(o.Height, protocol.SelectionSigning); err != nil || !bytes.Equal(materials, frozen) {
				t.Fatal("refusal or cancellation lost the frozen candidate", err)
			}
			if _, _, err := s.SignSelection(t.Context(), &o, &selection, nil, clock(11)); !errors.Is(err, signer.ErrAttemptClosed) {
				t.Fatalf("definitely unsigned Selection fenced the height past its deadline: %v", err)
			}
			attempt, err := s.ActiveAttempt(o.Height, o.Attempt)
			if err != nil || attempt != o.Attempt+1 || backend.calls != dispatches {
				t.Fatalf("attempt %d, signing calls %d: %v", attempt, backend.calls, err)
			}
			if body, _, err := s.Intent(o.Height, protocol.SelectionSigning); err != nil || body != nil {
				t.Fatal("closing left the expired Selection reserved", err)
			}
		})
	}
}

func TestLocalRetryDiscardsRemoteUnsignedProof(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	dir := t.TempDir()
	open := func(backend signing.Key) *signer.Signer {
		t.Helper()
		s, err := signer.Open(dir, backend, key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	remote := &remoteKey{LocalKey: key.Backend(), reply: func([]byte) ([]byte, error) {
		return nil, signing.ErrSigningRefused
	}}
	local := &delayedKey{LocalKey: key.Backend(), now: uint64(time.Now().Add(time.Hour).Unix())}
	r, materials := prepareSelection(t, dir, key, local.now)
	o, sel := r.Open, r.Selection
	s := open(remote)
	if _, _, err := s.SignSelection(t.Context(), &o, &sel, materials, clock(o.SelectionDeadline)); !errors.Is(err, signing.ErrSigningRefused) {
		t.Fatal("expected initial KMS refusal", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(local)
	if _, _, err := s.SignSelection(t.Context(), &o, &sel, nil, local); err == nil || errors.Is(err, signer.ErrAttemptClosed) {
		t.Fatal("late local signature closed the Attempt", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(remote)
	defer func() { _ = s.Close() }()
	if _, _, err := s.SignSelection(t.Context(), &o, &sel, nil, clock(local.now)); err == nil || errors.Is(err, signer.ErrAttemptClosed) || remote.calls != 1 || local.calls != 1 {
		t.Fatal("stale proof allowed closing after local dispatch", err)
	}
}

func TestCanceledResponsePersistsRemoteSignature(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var signed []byte
	backend := &remoteKey{LocalKey: key.Backend(), reply: func(sig []byte) ([]byte, error) {
		signed = bytes.Clone(sig)
		cancel()
		return sig, nil
	}}
	dir := t.TempDir()
	open := func() *signer.Signer {
		t.Helper()
		s, err := signer.Open(dir, backend, key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	r := sealSelectionForResult(t, dir, key, true, nil)
	s := open()
	if sig, err := s.SignResult(ctx, protocol.SnapshotSignedRecord(r), 0); !errors.Is(err, context.Canceled) || errors.Is(err, signer.ErrSigningResponseUnknown) || len(sig) != 0 {
		t.Fatalf("cancellation published or stranded the response: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer func() { _ = s.Close() }()
	if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); err != nil || !bytes.Equal(sig, signed) || backend.calls != 1 {
		t.Fatalf("reopening did not return the original response: %v", err)
	}
}

func TestResultRetryRequiresFrozenRecord(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	dir := t.TempDir()
	r := sealSelectionForResult(t, dir, key, true, nil)
	s, err := signer.Open(dir, key.Backend(), key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	signed, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*protocol.Record)
	}{
		{"candidate", func(v *protocol.Record) { v.OriginalInput = []byte{1} }},
		{"bid signature", func(v *protocol.Record) { v.Winner.Signature = protocol.NativeSignature{1} }},
		{"result signature", func(v *protocol.Record) { v.Signature = signed }},
		{"signer keys", func(v *protocol.Record) { v.SignerKeys = []protocol.SigningKey{key.PublicKey()} }},
		{"reveal witnesses", func(v *protocol.Record) { v.KeyRevealWitnesses = []protocol.KeyRevealSidecar{{}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retry := *r
			tc.change(&retry)
			if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(&retry), 0); !errors.Is(err, storage.ErrConflictingSigningIntent) || len(sig) != 0 {
				t.Fatalf("changed record returned %d signature bytes, err = %v", len(sig), err)
			}
		})
	}
	if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); err != nil || !bytes.Equal(sig, signed) {
		t.Fatalf("exact retry failed to recover the frozen signature: %v", err)
	}
}

func sealSelectionForResult(t *testing.T, dir string, key testkeys.Key, closeWindow bool, candidate []byte) *protocol.Record {
	t.Helper()
	s, err := signer.Open(dir, key.Backend(), key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	r := &protocol.Record{
		Open: protocol.Open{Height: 1, Attempt: 1, MaxCandidateBytes: protocol.MinCandidateBytes, ProtocolVersion: testkeys.Version, BidDeadline: 10, SelectionDeadline: 12, RevealWindow: 2,
			ValidatorKeyID: key.PublicKey().ID(protocol.NetworkInstanceID{})},
		Selection: protocol.Selection{SignedTime: 10, RevealDeadline: 12},
		Header:    protocol.ResultHeader{Height: 1, Time: 14, Kind: uint8(protocol.NoReveal)},
		Decision:  protocol.AuctionDecision{DecisionWindowStart: 10},
	}
	auction, err := r.Open.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	r.Selection.AuctionID, r.Winner.Bid.AuctionID = auction, auction
	r.OriginalInput = candidate
	if candidate == nil {
		candidate = []byte{8, 0, 0, 0, 8, 0, 0, 0}
	}
	r.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, candidate)
	r.Winner.Bid.Payload = protocol.PayloadCommitment(protocol.Hash(auction), r.Winner.Descriptor, nil)
	r.Selection.WinningBid, err = r.Winner.Bid.BidID()
	if err != nil {
		t.Fatal(err)
	}

	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	completeIntake(t, s, r.Open)
	materials := selectionBytes(t, r)
	if _, _, err := s.SignSelection(t.Context(), &r.Open, &r.Selection, materials, clock(10)); err != nil {
		t.Fatal(err)
	}
	if closeWindow {
		if err := s.StoreReceivedDelivery(1, 0, r.Selection.RevealDeadline, nil); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestSafeSignerRejectsUnregisteredPredicate(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	dir := t.TempDir()
	r := sealSelectionForResult(t, dir, key, false, []byte{0xff})
	s, err := signer.Open(dir, key.Backend(), key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	delivery, err := protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: r.OriginalInput})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StoreReceivedDelivery(r.Open.Height, 0, r.Selection.RevealDeadline, delivery); err != nil {
		t.Fatal(err)
	}
	r.Header.Kind = uint8(protocol.InvalidPayload)
	r.Decision.Predicate = 255
	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); err == nil || sig != nil {
		t.Fatal("signed a result with an unregistered predicate", err)
	}
	if body, _, err := s.Intent(r.Open.Height, protocol.ResultSigning); err != nil || body != nil {
		t.Fatal("unregistered predicate reserved the Result duty", err)
	}
	r.Decision.Predicate = protocol.InvalidTransactionCountPredicate
	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	if sig, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); err == nil || sig != nil {
		t.Fatal("signed a count fault over malformed SSZ", err)
	}
	r.Decision.Predicate = protocol.InvalidCandidateSSZPredicate
	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); err != nil {
		t.Fatal("registered invalidity predicate failed to seal", err)
	}
}

func TestInvalidSelectionBeforeReservation(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	dir := t.TempDir()
	r := sealSelectionForResult(t, dir, key, true, nil)
	db, err := storage.OpenSignerJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	slot := storage.NewSigningSlot(protocol.SelectionSigning, r.Open.Height)
	sig, err := slot.ReadSignature(db)
	if err != nil || sig == nil {
		t.Fatal("missing Selection signature", err)
	}
	(*sig)[0] ^= 1
	if err := errors.Join(slot.StoreSignature(db, *sig), db.Close()); err != nil {
		t.Fatal(err)
	}

	s, err := signer.Open(dir, key.Backend(), key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if signed, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); !errors.Is(err, storage.ErrInvalidStoredSignature) || signed != nil {
		t.Fatal("expected rejection of corrupted Selection before Result reservation", err)
	}
	if body, _, err := s.Intent(r.Open.Height, protocol.ResultSigning); err != nil || body != nil {
		t.Fatal("unexpected Result intent", err)
	}
}

func TestSafeSignerDecisionWindow(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	dir := t.TempDir()
	r := sealSelectionForResult(t, dir, key, false, nil)
	open := func() *signer.Signer {
		t.Helper()
		s, err := signer.Open(dir, key.Backend(), key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	notice, err := protocol.NewRecoveryNotice(r.Open, r.Selection, 1, r.Selection.RevealDeadline+1)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := s.SignNotice(t.Context(), &notice)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer func() { _ = s.Close() }()
	if _, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 0); err == nil || err.Error() != "result uses superseded delivery round" {
		t.Fatalf("obsolete worker reserved Result: %v", err)
	}
	if _, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 1); err == nil || err.Error() != "result window differs from durable delivery authorization" {
		t.Fatalf("caller-supplied round bypassed window binding: %v", err)
	}
	r.Decision.DecisionWindowStart, r.Header.Time = notice.WindowStart, notice.RevealDeadline
	if _, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 1); err == nil || err.Error() != "result differs from signing context or BodyRoot" {
		t.Fatalf("accepted an unrelated BodyRoot: %v", err)
	}
	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StoreReceivedDelivery(r.Open.Height, 0, r.Selection.RevealDeadline, nil); err == nil {
		t.Fatal("obsolete worker persisted delivery after Notice")
	}
	if err := s.StoreReceivedDelivery(r.Open.Height, 1, notice.RevealDeadline, nil); err != nil {
		t.Fatal(err)
	}
	next, err := protocol.NewRecoveryNotice(r.Open, r.Selection, 2, notice.RevealDeadline+1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignNotice(t.Context(), &next); err == nil || err.Error() != "recovery intent conflicts with prior delivery judgment" {
		t.Fatalf("opened recovery after irrevocable delivery: %v", err)
	}
	sealed, release := make(chan struct{}), make(chan struct{})
	s.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.ResultSigning && stage == "intent" {
			close(sealed)
			<-release
		}
	}
	result, recovery := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := s.SignResult(t.Context(), protocol.SnapshotSignedRecord(r), 1)
		result <- err
	}()
	select {
	case <-sealed:
	case err := <-result:
		t.Fatal("Result did not reserve the current window:", err)
	}
	go func() {
		_, err := s.SignNotice(t.Context(), &next)
		recovery <- err
	}()
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := <-recovery; err == nil || err.Error() != "recovery conflicts with sealed Result duty" {
		t.Fatalf("new Notice crossed Result reservation: %v", err)
	}
	s.OnSigningStage = nil
	if same, err := s.SignNotice(t.Context(), &notice); err != nil || !bytes.Equal(same, sig) {
		t.Fatalf("could not repeat original completed Notice: %v", err)
	}
}

func TestSignOpenAttemptLifecycle(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	for _, tc := range []struct {
		name    string
		advance bool
		attempt uint64
		allowed bool
	}{
		{"future attempt", false, 2, false},
		{"closed attempt", true, 1, false},
		{"confirmed advance", true, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := signer.Open(dir, key.Backend(), key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
			if err != nil {
				t.Fatal(err)
			}
			o := protocol.Open{Height: 1, Attempt: 1, ProtocolVersion: testkeys.Version, ValidatorKeyID: key.PublicKey().ID(protocol.NetworkInstanceID{}), BidDeadline: 8, SelectionDeadline: 10, RevealWindow: 2}
			if _, err := s.SignOpen(t.Context(), &o, nil); err != nil {
				t.Fatal(err)
			}
			if tc.advance {
				if err := s.CloseAttempt(1, 1); !errors.Is(err, signer.ErrAttemptClosed) {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = signer.Open(dir, key.Backend(), key.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			o.Attempt = tc.attempt
			sig, err := s.SignOpen(t.Context(), &o, nil)
			if tc.allowed {
				if err != nil || protocol.VerifySignature(protocol.SignaturePolicyFor(o.ProtocolVersion), protocol.OpenSigning, &o, sig, key.PublicKey()) != nil {
					t.Fatal("missing valid successor", err)
				}
				return
			}
			if !errors.Is(err, storage.ErrConflictingSigningIntent) || len(sig) != 0 {
				t.Fatal("returned inactive Open", err)
			}
			if !tc.advance {
				if body, _, err := s.Intent(1, protocol.OpenSigning, 2); err != nil || body != nil {
					t.Fatal("reserved future Open", err)
				}
				o.Attempt = 1
				completeIntake(t, s, o)
				r := selectionRecord(t, o, 9)
				if _, _, err := s.SignSelection(t.Context(), &o, &r.Selection, selectionBytes(t, r), clock(9)); err != nil {
					t.Fatal("active Selection blocked", err)
				}
			}
		})
	}
}

func TestSignSelectionBinding(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"missing Open", "unsigned Open", "never started", "pending", "different Open", "old auction", "foreign bid", "wrong winner", "wrong body", "wrong materials Open", "early selection", "late selection", "invalid window", "missing materials"} {
		t.Run(mode, func(t *testing.T) {
			s, err := testkeys.Open(t.TempDir(), private, l1source.ArchivedFacts{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			o := protocol.Open{Height: 1, Attempt: 1, ProtocolVersion: testkeys.Version, ValidatorKeyID: s.Key().ID(protocol.NetworkInstanceID{}), BidDeadline: 8, SelectionDeadline: 10, RevealWindow: 2}
			old, err := o.AuctionID()
			if err != nil {
				t.Fatal(err)
			}
			if mode == "old auction" {
				if _, err = s.SignOpen(t.Context(), &o, nil); err != nil {
					t.Fatal(err)
				}
				if err = s.CloseAttempt(1, 1); !errors.Is(err, signer.ErrAttemptClosed) {
					t.Fatal(err)
				}
				o.Attempt++
			}
			if mode == "unsigned Open" {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s.OnSigningStage = func(_ protocol.SigningPurpose, stage string) {
					if stage == "intent" {
						cancel()
					}
				}
				if _, err = s.SignOpen(ctx, &o, nil); !errors.Is(err, context.Canceled) {
					t.Fatal("expected interrupted Open", err)
				}
			} else if mode != "missing Open" {
				if _, err = s.SignOpen(t.Context(), &o, nil); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "missing Open" && mode != "never started" {
				if err = s.SetBidIntakePending(o, true); err != nil {
					t.Fatal(err)
				}
				if mode != "pending" {
					if err = s.SetBidIntakePending(o, false); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "different Open" {
				o.SelectionDeadline++
			}
			r := selectionRecord(t, o, 9)
			switch mode {
			case "old auction":
				r.Selection.AuctionID = old
				r.Winner.Bid.AuctionID = old
				r.Selection.WinningBid, err = r.Winner.Bid.BidID()
			case "foreign bid":
				r.Winner.Bid.AuctionID[0] ^= 1
				r.Selection.WinningBid, err = r.Winner.Bid.BidID()
			case "wrong winner":
				r.Selection.WinningBid[0] ^= 1
			case "wrong materials Open":
				other := o
				other.OpenTime++
				r = selectionRecord(t, other, 9)
			case "early selection":
				r = selectionRecord(t, o, o.BidDeadline-1)
			case "late selection":
				r = selectionRecord(t, o, o.SelectionDeadline+1)
			case "invalid window":
				r.Selection.RevealDeadline++
			}
			if err != nil {
				t.Fatal(err)
			}
			raw := selectionBytes(t, r)
			if mode == "missing materials" {
				raw = nil
			}
			if mode == "wrong body" {
				r.Selection.SignedTime++
				r.Selection.RevealDeadline++
			}
			s.OnSigningStage = func(_ protocol.SigningPurpose, stage string) { t.Errorf("reached %s", stage) }
			if sig, fresh, err := s.SignSelection(t.Context(), &o, &r.Selection, raw, clock(9)); err == nil || fresh || len(sig) != 0 {
				t.Fatal("accepted invalid Selection", err)
			}
			if body, _, err := s.Intent(1, protocol.SelectionSigning); err != nil || body != nil {
				t.Fatal("reserved invalid Selection", err)
			}
		})
	}
}

func selectionRecord(t *testing.T, o protocol.Open, now uint64) *protocol.Record {
	t.Helper()
	id, err := o.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	r := &protocol.Record{Open: o, Selection: protocol.Selection{AuctionID: id, SignedTime: now, RevealDeadline: now + o.RevealWindow}}
	r.Winner.Bid.AuctionID = id
	r.Selection.WinningBid, err = r.Winner.Bid.BidID()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func selectionBytes(t *testing.T, r *protocol.Record) []byte {
	t.Helper()
	raw, err := protocol.MarshalSSZ(&signer.SelectionMaterials{Record: *r})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func completeIntake(t *testing.T, s *signer.Signer, o protocol.Open) {
	t.Helper()
	if _, err := s.SignOpen(t.Context(), &o, nil); err != nil {
		t.Fatal(err)
	}
	for _, pending := range []bool{true, false} {
		if err := s.SetBidIntakePending(o, pending); err != nil {
			t.Fatal(err)
		}
	}
}

func prepareSelection(t *testing.T, dir string, key testkeys.Key, deadline uint64) (*protocol.Record, []byte) {
	t.Helper()
	s, err := testkeys.Open(dir, key.Private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	o := protocol.Open{Height: 1, Attempt: 1, ProtocolVersion: testkeys.Version, ValidatorKeyID: key.PublicKey().ID(protocol.NetworkInstanceID{}), BidDeadline: deadline - 1, SelectionDeadline: deadline, RevealWindow: 2}
	completeIntake(t, s, o)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	r := selectionRecord(t, o, deadline)
	return r, selectionBytes(t, r)
}

func TestSelectionSigningTime(t *testing.T) {
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := testkeys.Open(t.TempDir(), private, l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	o := protocol.Open{Height: 1, Attempt: 1, ProtocolVersion: testkeys.Version, ValidatorKeyID: s.Key().ID(protocol.NetworkInstanceID{}), BidDeadline: 8, SelectionDeadline: 10, RevealWindow: 2}
	completeIntake(t, s, o)
	r := selectionRecord(t, o, 9)
	raw := selectionBytes(t, r)
	for _, now := range []clock{7, 8} {
		if sig, fresh, err := s.SignSelection(t.Context(), &o, &r.Selection, raw, now); err == nil || fresh || len(sig) != 0 {
			t.Errorf("signed at %d: %v", now, err)
		}
		if body, _, err := s.Intent(1, protocol.SelectionSigning); err != nil || body != nil {
			t.Fatal("reserved early Selection", err)
		}
	}
	// Interrupt the first dispatch, then retry after a clock rollback.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.OnSigningStage = func(_ protocol.SigningPurpose, stage string) {
		if stage == "intent" {
			cancel()
		}
	}
	if _, _, err := s.SignSelection(ctx, &o, &r.Selection, raw, clock(9)); !errors.Is(err, context.Canceled) {
		t.Fatal("failed to interrupt reserved Selection", err)
	}
	s.OnSigningStage = nil
	if sig, fresh, err := s.SignSelection(t.Context(), &o, &r.Selection, nil, clock(8)); err == nil || fresh || len(sig) != 0 {
		t.Fatal("signed reserved Selection early", err)
	}
	sig, fresh, err := s.SignSelection(t.Context(), &o, &r.Selection, nil, clock(9))
	if err != nil || !fresh || len(sig) == 0 {
		t.Fatal("did not sign at SignedTime", err)
	}
	for _, now := range []clock{7, 11} {
		again, fresh, err := s.SignSelection(t.Context(), &o, &r.Selection, nil, now)
		if err != nil || fresh || !bytes.Equal(sig, again) {
			t.Fatalf("lost signed Selection at %d: %v", now, err)
		}
	}
}
