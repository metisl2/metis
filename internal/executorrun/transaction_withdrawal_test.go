package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/txmanager"
	"github.com/metisl2/metis/txpool"
)

type lostCancellation struct {
	txmanager.Backend
	signed *types.Transaction
}

func (s *lostCancellation) SignTransaction(ctx context.Context, req txmanager.SigningRequest) (*types.Transaction, error) {
	tx, e := s.Backend.SignTransaction(ctx, req)
	if e != nil {
		return nil, e
	}
	s.signed = tx
	return nil, errors.New("lost cancellation signature")
}

type awaitingSignature struct {
	txmanager.Backend
	onSigned func()
}

func (s awaitingSignature) SignTransaction(ctx context.Context, req txmanager.SigningRequest) (*types.Transaction, error) {
	result, err := s.Backend.SignTransaction(ctx, req)
	if err == nil {
		s.onSigned()
	}
	return result, err
}

// Change the real worker permission file after the keystore has signed, before
// returning its signature to the coordinator. Reconcile after archive replay.
func withdrawDuringArchiveSignature(t *testing.T, w worker, p scheduler.Permission, archived *types.Transaction, key txmanager.Backend) func(*big.Int) {
	t.Helper()
	ctx := t.Context()
	_, view, err := w.head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	w.diagnostics = &diagnostics
	var observers []*txmanager.Manager
	for _, expired := range []bool{false, true} {
		w.permit = filepath.Join(t.TempDir(), "permission.json")
		write := func(permit scheduler.Permission) {
			body, err := json.Marshal(permit)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(w.permit, body, 0600); err != nil {
				t.Fatal(err)
			}
		}
		write(p)
		key := awaitingSignature{key, func() {
			changed := p
			if expired {
				changed.Expires = time.Unix(1, 0)
			} else {
				changed.Tasks = nil
			}
			write(changed)
		}}
		root := t.TempDir()
		if err := txmanager.Initialize(ctx, root, w.cfg.Domain, w.client, view); err != nil {
			t.Fatal(err)
		}
		m, err := txmanager.Open(root, w.cfg.Domain, metisFeeChain{w.client}, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		observers = append(observers, m)
		reason := "message has no current spending permission"
		if expired {
			reason = "expired or invalid operator spending permission"
		}
		if err = w.prepared(ctx, m, view, archived.Nonce()); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatal("wrong rejection after keystore signed", err, diagnostics.String())
		}
		r, err := m.Record(archived.Nonce())
		if err != nil || len(r.Versions) != 1 || r.Versions[0].Hash != archived.Hash() || r.Versions[0].Attempts != 0 || r.Versions[0].SigningAttempts != 1 || r.Versions[0].BroadcastAccepted {
			t.Fatal("withdrawn transaction broadcast or missing", r, err)
		}
	}
	return func(da *big.Int) {
		t.Helper()
		_, head, err := w.head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := w.client.TransactionReceipt(ctx, archived.Hash())
		if err != nil {
			t.Fatal(err)
		}
		fee := new(big.Int).Mul(receipt.EffectiveGasPrice, new(big.Int).SetUint64(receipt.GasUsed))
		for _, m := range observers {
			// A later duplicate is absent from these independent journals.
			if _, err = m.Reconcile(ctx, head); err != nil && !errors.Is(err, txmanager.ErrUnknownNonce) {
				t.Fatal(err)
			}
			r, err := m.Record(archived.Nonce())
			if err != nil || r.Included == nil || r.Included.Hash != archived.Hash() || r.Included.Authorization != p.Authorization || r.Included.ExecutionFee.Cmp(fee) != 0 || r.Included.ActualDAWei.Cmp(da) != 0 || r.Versions[0].Attempts != 0 {
				t.Fatal("late inclusion with withdrawn authority misaccounted", r, err)
			}
		}
	}
}

// Lose a real signature before journal persistence, then exercise the offline
// report, preview and idempotent retry against the same installed parent.
func recoverLostCancellation(t *testing.T, sc scheduler.Configuration, permit scheduler.Permission, op txmanager.Operation, backend txmanager.Backend, first *txpool.Pool, record func() txmanager.Record) {
	t.Helper()
	ctx := t.Context()
	write := archiveWriter(t)
	config := write("config.json", sc)
	c, e := ethclient.DialContext(ctx, sc.RPC)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	signer := &lostCancellation{Backend: backend}
	w := worker{cfg: sc, client: c, permit: write("cancel.json", permit)}
	m, e := txmanager.Open(sc.JournalRoot, sc.Domain, metisFeeChain{c}, signer)
	if e != nil {
		t.Fatal(e)
	}
	w.manager = m
	e = m.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return w.runOperation(ctx, out, op, permit) })
	if closeErr := m.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if e == nil || !strings.Contains(e.Error(), "lost cancellation signature") || signer.signed == nil {
		t.Fatal("missing interruption", e)
	}
	frozen := record().Versions[1]
	if frozen.SigningAttempts != 1 || frozen.Attempts != 0 || len(frozen.Raw) != 0 || first.PooledTransaction(signer.signed.Hash()) != nil {
		t.Fatal("signature response was not lost")
	}
	permit.FeeCapWei, permit.TipCapWei = signer.signed.GasFeeCap(), signer.signed.GasTipCap()
	file := write("bounded.json", permit)
	if e := Transaction(ctx, io.Discard, config, file, txmanager.Operation{Action: txmanager.ActionCancel, Nonce: op.Nonce, Intent: op.Intent}); !errors.Is(e, txmanager.ErrFeeCap) {
		t.Fatal("fresh bump should exceed caps", e)
	}
	var report struct {
		SigningVersion uint64
		SigningDigest  common.Hash
	}
	var out bytes.Buffer
	if e := Transaction(ctx, &out, config, "", txmanager.Operation{Action: txmanager.ActionReport, Nonce: op.Nonce}); e != nil {
		t.Fatal(e)
	}
	if e := json.Unmarshal(out.Bytes(), &report); e != nil || report.SigningVersion != 2 || report.SigningDigest != frozen.Digest {
		t.Fatal("no target for lost cancellation", e)
	}
	resume := txmanager.Operation{Action: txmanager.ActionResumeSigning, Nonce: op.Nonce, Intent: op.Intent, Version: report.SigningVersion, ExpectedDigest: report.SigningDigest}
	for _, change := range []func(*txmanager.Operation){
		func(o *txmanager.Operation) { o.Version-- },
		func(o *txmanager.Operation) { o.ExpectedDigest[0] ^= 1 },
		func(o *txmanager.Operation) { o.Intent[0] ^= 1 },
	} {
		stale := resume
		change(&stale)
		if e := Transaction(ctx, io.Discard, config, file, stale); !errors.Is(e, txmanager.ErrBusy) {
			t.Fatal("stale signing target", e)
		}
	}
	wrong := permit
	wrong.Authorization = common.Hash{3}
	if e := Transaction(ctx, io.Discard, config, write("wrong.json", wrong), resume); !errors.Is(e, txmanager.ErrBusy) {
		t.Fatal("changed cancellation permission", e)
	}
	other := sc
	other.KeystoreFile, other.PasswordFile = "", ""
	other.KMSKeyARN = "arn:aws:kms:us-east-1:111122223333:key/other"
	otherConfig := write("other-key.json", other)
	for _, apply := range []bool{false, true} {
		mismatch := resume
		mismatch.Apply, mismatch.ID = apply, "recover-cancel"
		if e := Transaction(ctx, io.Discard, otherConfig, file, mismatch); e == nil || !strings.Contains(e.Error(), "different key") {
			t.Fatal("expected a local key mismatch before claiming the operation", apply, e)
		}
	}
	limited := sc
	limited.Recovery.MaxSignAttempts = new(uint64(1))
	if e := Transaction(ctx, io.Discard, write("limited.json", limited), file, resume); e == nil || !strings.Contains(e.Error(), "signature attempt limit") {
		t.Fatal("exhausted signer", e)
	}
	if e := Transaction(ctx, io.Discard, config, file, resume); e != nil || record().Versions[1].SigningAttempts != 1 {
		t.Fatal("preview signed", e)
	}
	resume.Apply, resume.ID = true, op.ID
	if e := Transaction(ctx, io.Discard, config, file, resume); e == nil {
		t.Fatal("reused operation ID")
	}
	resume.ID = "recover-cancel"
	for range 2 {
		if e := Transaction(ctx, io.Discard, config, file, resume); e != nil {
			t.Fatal(e)
		}
	}
	if got := record().Versions[1]; got.Hash != signer.signed.Hash() || got.Digest != frozen.Digest || got.Attempts != 1 {
		t.Fatal("changed cancellation request or sent twice")
	}
}
