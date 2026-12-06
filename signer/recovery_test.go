package signer_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/testsigner"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
)

type interruptedKey struct {
	key   testsigner.Key
	calls int
}

var errLost = errors.New("signature response lost")

func (k *interruptedKey) PublicKey() protocol.KeyRecord { return k.key.PublicKey() }
func (k *interruptedKey) Address() common.Address       { return k.key.Address() }

func (k *interruptedKey) SignDigest(ctx context.Context, d common.Hash) (protocol.NativeSignature, error) {
	k.calls++
	sig, err := k.key.SignDigest(ctx, d)
	if err == nil && k.calls == 1 {
		return protocol.NativeSignature{}, errLost
	}
	return sig, err
}

type clock uint64

func (c clock) Now() uint64 { return uint64(c) }

func TestInterruptedBid(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	backend := &interruptedKey{key: testsigner.Key{Private: key}}
	dir := t.TempDir()
	open := func() *signer.Signer {
		s, err := signer.Open(dir, backend, (testsigner.Key{Private: key}).PublicKey(), l1source.ArchivedFacts{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	o := protocol.Open{ProtocolProfile: testsigner.Profile, Height: 1, Attempt: 1, BidDeadline: 10}
	b := protocol.Bid{Amount: 2}
	materials := []byte("original bid input")
	if _, err := s.SignBid(t.Context(), &o, &b, materials, clock(9)); !errors.Is(err, errLost) {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	replacement, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other := &interruptedKey{key: testsigner.Key{Private: replacement}}
	changed, err := signer.Open(dir, other, other.PublicKey(), l1source.ArchivedFacts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := changed.SignBid(t.Context(), &o, &b, materials, clock(9)); err == nil || err.Error() != "conflicting durable signing intent" || other.calls != 0 {
		t.Fatalf("reserved request reissued under a different key: %v", err)
	}
	if err := changed.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer func() { _ = s.Close() }()
	conflict := b
	conflict.SequencerIndex++
	if _, err := s.SignBid(t.Context(), &o, &conflict, materials, clock(9)); err == nil || err.Error() != "conflicting durable signing intent" {
		t.Fatalf("conflicting retry: %v", err)
	}
	sig, err := s.SignBid(t.Context(), &o, &b, materials, clock(10))
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.VerifySignature(protocol.SignaturePolicyFor(o.ProtocolProfile), protocol.BidSigning, &b, sig, testsigner.Key{Private: key}.PublicKey()); err != nil {
		t.Fatal(err)
	}
	got, err := s.SignBid(t.Context(), &o, &b, []byte("different retransmission materials"), clock(11))
	if err != nil || !bytes.Equal(got, sig) || backend.calls != 2 {
		t.Fatalf("saved response differs or backend dispatched again: calls=%d err=%v", backend.calls, err)
	}
	_, firstMaterials, err := s.Intent(o.Height, protocol.BidSigning, o.Attempt, b.Amount)
	if err != nil || string(firstMaterials) != string(materials) {
		t.Fatalf("retry replaced original recovery materials: %q %v", firstMaterials, err)
	}

}

// The operator cannot infer when a remote signing request completed from a late response.
type delayedKey struct {
	testsigner.Key
	now   uint64
	calls int
}

func (k *delayedKey) EndOfSecond(at uint64) time.Time {
	return time.Unix(int64(at)+1, 0)
}
func (k *delayedKey) Now() uint64 { return k.now }
func (k *delayedKey) SignDigest(ctx context.Context, d common.Hash) (protocol.NativeSignature, error) {
	k.calls++
	deadline, ok := ctx.Deadline()
	if !ok || !deadline.Equal(k.EndOfSecond(k.now)) {
		return protocol.NativeSignature{}, errors.New("missing transport deadline")
	}
	k.now++
	return k.Key.SignDigest(ctx, d)
}

func TestLateSelectionResponse(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	backend := &delayedKey{now: uint64(time.Now().Add(time.Hour).Unix())}
	backend.Private = key
	dir := t.TempDir()
	open := func() *signer.Signer {
		s, err := signer.Open(dir, backend, (testsigner.Key{Private: key}).PublicKey(), l1source.ArchivedFacts{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	o := protocol.Open{ProtocolProfile: testsigner.Profile, Height: 1, Attempt: 1, SelectionDeadline: backend.now}
	sel := protocol.Selection{SignedTime: backend.now}
	for _, stage := range []string{"initial response", "restart"} {
		s := open()
		sig, err := s.SignSelection(t.Context(), &o, &sel, nil, backend)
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
	if s, err := signer.Open(t.TempDir(), testsigner.Key{Private: key}, (testsigner.Key{Private: other}).PublicKey(), l1source.ArchivedFacts{}); err == nil {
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
	backend := &interruptedKey{key: testsigner.Key{Private: key}, calls: 1}
	s, err := signer.Open(t.TempDir(), backend, (testsigner.Key{Private: key}).PublicKey(), l1source.ArchivedFacts{})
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
	open := protocol.Open{ProtocolProfile: testsigner.Profile, Height: 1, Attempt: 1, SelectionDeadline: 10}
	if _, err := s.SignOpen(t.Context(), &open, nil); err != nil {
		t.Fatal(err)
	}
	s.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.SelectionSigning && stage == "intent" {
			halt = true
		}
	}
	if _, err := s.SignSelection(t.Context(), &open, &protocol.Selection{}, nil, clock(9)); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("selection after conflict: %v", err)
	}
	if _, err := s.SignResult(t.Context(), &protocol.ResultHeader{ProtocolProfile: testsigner.Profile, Height: open.Height}, nil); !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("result after conflict: %v", err)
	}
	if backend.calls != 2 {
		t.Fatalf("unexpected dispatch after opening the auction: calls=%d", backend.calls)
	}
}

type notifyingKey struct {
	testsigner.Key
	beforeResponse func()
}

func (k notifyingKey) SignDigest(ctx context.Context, digest common.Hash) (protocol.NativeSignature, error) {
	sig, err := k.Key.SignDigest(ctx, digest)
	k.beforeResponse()
	return sig, err
}

func TestL1ConflictSuppressesSignatureReturnedByBackend(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	halt := false
	backend := notifyingKey{testsigner.Key{Private: key}, func() { halt = true }}
	s, err := signer.Open(t.TempDir(), backend, (testsigner.Key{Private: key}).PublicKey(), l1source.ArchivedFacts{})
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
	h := protocol.ResultHeader{ProtocolProfile: testsigner.Profile, Height: 1}
	if sig, err := s.SignResult(t.Context(), &h, nil); len(sig) != 0 || !errors.Is(err, l1source.ErrFinalityConflict) {
		t.Fatalf("backend result escaped the safety halt: sig=%x err=%v", sig, err)
	}
	if body, _, err := s.Intent(h.Height, protocol.ResultSigning); body == nil || err != nil {
		t.Fatalf("backend request must retain its reserved intent: %v", err)
	}
}
