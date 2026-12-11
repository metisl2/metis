package executorrun

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/executor/txmanager"
)

type awaitingSignature struct {
	txmanager.Backend
	onSigned func()
}

func (s awaitingSignature) SignTx(ctx context.Context, tx *types.Transaction, rules types.Signer) (*types.Transaction, error) {
	result, err := s.Backend.SignTx(ctx, tx, rules)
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
		m, err := txmanager.Open(t.TempDir(), w.cfg.Domain, metisFeeChain{w.client}, key, w.spendingQuote)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		observers = append(observers, m)
		reason := "message has no current spending permission"
		if expired {
			reason = "expired or invalid operator spending permission"
		}
		if err = w.prepared(ctx, m, view, archived.Nonce(), false); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatal("wrong rejection after keystore signed", err)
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
