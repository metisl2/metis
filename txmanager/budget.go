// Working-account limits are evaluated under the same lock as nonce reservation.
package txmanager

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type SpendingApproval struct {
	// Expires bounds this approval only. Signed versions remain liabilities.
	Expires                                    time.Time
	DA                                         *DAQuote
	Balance, Daily, MinimumBalance, Cumulative *big.Int
}

const secondsPerUTCDay = 24 * 60 * 60

var spendCursor = []byte("spending/through")
var (
	ErrBudget     = errors.New("working account spending limit exceeded")
	ErrDaily      = fmt.Errorf("%w: daily budget", ErrBudget)
	ErrCumulative = fmt.Errorf("%w: cumulative authorization", ErrBudget)
	ErrBalance    = fmt.Errorf("%w: retained balance", ErrBudget)
)

func (m *Manager) accountedThrough() (uint64, error) {
	b, c, err := m.db.Get(spendCursor)

	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	if len(b) != 8 {
		return 0, errors.New("invalid spend cursor")
	}
	return binary.BigEndian.Uint64(b), nil
}

func spendTotal(r pebble.Reader, key []byte) (*big.Int, error) {
	b, c, err := r.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return new(big.Int), nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	return new(big.Int).SetBytes(b), nil
}

func dayKey(timestamp uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("spending/day/"), timestamp/secondsPerUTCDay)
}

func permissionKey(id common.Hash) []byte { return append([]byte("spending/permit/"), id[:]...) }
func (i *Inclusion) networkFee() *big.Int {
	cost := new(big.Int).Set(i.ExecutionFee)
	if i.ActualBlobWei != nil {
		cost.Add(cost, i.ActualBlobWei)
	}
	if i.ActualDAWei != nil {
		cost.Add(cost, i.ActualDAWei)
	}
	return cost
}

func changeSpend(b *pebble.Batch, r pebble.Reader, i *Inclusion, undo bool) error {
	if i == nil || i.ExecutionFee == nil {
		return errors.New("missing canonical cost")
	}
	cost := i.networkFee()
	keys := [][]byte{dayKey(i.BlockTime)}
	if !i.External {
		keys = append(keys, permissionKey(i.Authorization))
	}
	for _, key := range keys {
		total, err := spendTotal(r, key)
		if err != nil {
			return err
		}
		if undo {
			total.Sub(total, cost)
		} else {
			total.Add(total, cost)
		}
		if total.Sign() < 0 {
			return errors.New("negative canonical spending")
		}
		if err = b.Set(key, total.Bytes(), nil); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) rollbackSpend(b *pebble.Batch, n uint64) error {
	through, err := m.accountedThrough()
	if err != nil || through <= n {
		return err
	}
	old, err := m.Record(n)
	if err != nil {
		return err
	}
	if err = changeSpend(b, m.db, old.Included, true); err != nil {
		return err
	}
	return b.Set(spendCursor, binary.BigEndian.AppendUint64(nil, n), nil)
}

func (m *Manager) authorizeSpend(ctx context.Context, view View, id common.Hash, nonce uint64, candidate *big.Int, p *SpendingApproval) error {
	for _, v := range []*big.Int{p.Balance, p.Daily, p.MinimumBalance, p.Cumulative} {
		if v == nil || v.Sign() < 0 {
			return errors.New("invalid account spending limits")
		}
	}
	next, err := m.nextNonce()
	if err != nil {
		return err
	}
	day, err := spendTotal(m.db, dayKey(view.Block.Time))
	if err != nil {
		return err
	}
	permit, err := spendTotal(m.db, permissionKey(id))
	if err != nil {
		return err
	}
	pending, authorized, err := m.pendingSpend(next, nonce, id, candidate)
	if err != nil {
		return err
	}
	permit.Add(permit, authorized)
	switch {
	case day.Add(day, pending).Cmp(p.Daily) > 0:
		return ErrDaily
	case permit.Cmp(p.Cumulative) > 0:
		return ErrCumulative
	case new(big.Int).Sub(p.Balance, pending).Cmp(p.MinimumBalance) < 0:
		return ErrBalance
	}
	return nil
}

// CheckSpend runs the same authorization before a scheduler reserves its queue rows.
func (m *Manager) CheckSpend(ctx context.Context, view View, intent Intent, tx *types.Transaction) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.authorizedReservation(ctx, view, intent, tx, nil)
	return err
}

func (m *Manager) pendingSpend(next, nonce uint64, id common.Hash, candidate *big.Int) (*big.Int, *big.Int, error) {
	pending := new(big.Int).Set(candidate)
	permit := new(big.Int).Set(candidate)
	err := m.eachPending(next, func(n uint64, r Record) {
		accountMax, permitMax := new(big.Int), new(big.Int)
		for _, v := range r.Versions {
			exposure := v.Reservation.OperatingTotalWei
			if exposure.Cmp(accountMax) > 0 {
				accountMax.Set(exposure)
			}
			if v.Authorization == id && exposure.Cmp(permitMax) > 0 {
				permitMax.Set(exposure)
			}
		}
		if n == nonce {
			accountMax.Sub(accountMax, candidate)
			permitMax.Sub(permitMax, candidate)
		}
		if accountMax.Sign() > 0 {
			pending.Add(pending, accountMax)
		}
		if permitMax.Sign() > 0 {
			permit.Add(permit, permitMax)
		}
	})
	if err != nil {
		return nil, nil, err
	}
	return pending, permit, nil
}
