package txmanager

import (
	"encoding/json"
	"errors"
	"math/big"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
)

type Counters struct {
	Broadcast, Replay, Replacement, Inclusion, Reorg, DAOverrun, SignErrors uint64
	SignSeconds                                                             float64
	NetworkFeeWei, CanonicalFeeWei                                          big.Int
}

func (m *Manager) counters() (Counters, error) {
	var c Counters
	b, closer, err := m.db.Get([]byte("counters"))
	if errors.Is(err, pebble.ErrNotFound) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	defer func() { _ = closer.Close() }()
	err = json.Unmarshal(b, &c)
	return c, err
}

func (m *Manager) count(b *pebble.Batch, r Record, next *uint64, n uint64) error {
	c, err := m.counters()
	if err != nil {
		return err
	}
	if next != nil {
		if err = m.countInclusion(&c, n, r, *next == n); err != nil {
			return err
		}
	} else if len(r.Versions) > 0 {
		v := r.Versions[len(r.Versions)-1]
		if m.sending {
			if v.Attempts > 1 {
				c.Replay++
			} else {
				c.Broadcast++
			}
		}
		if len(r.Versions) > 1 && v.SigningAttempts == 1 && len(v.Raw) == 0 {
			prior, e := m.Record(n)
			if e != nil && !errors.Is(e, pebble.ErrNotFound) {
				return e
			}
			if len(prior.Versions) < len(r.Versions) && v.Purpose != CancelPurpose {
				c.Replacement++
			}
		}
	}
	data, err := json.Marshal(&c)
	if err != nil {
		return err
	}
	return b.Set([]byte("counters"), data, nil)
}

func (m *Manager) countInclusion(c *Counters, n uint64, r Record, rewind bool) error {
	i := r.Included
	if rewind {
		c.Reorg++
		if len(r.PastInclusions) > 0 {
			i = &r.PastInclusions[len(r.PastInclusions)-1]
		} else {
			old, e := m.Record(n)
			if e != nil {
				return e
			}
			i = old.Included
		}
	}
	cost := i.networkFee()
	if rewind {
		c.CanonicalFeeWei.Sub(&c.CanonicalFeeWei, cost)
	} else {
		c.CanonicalFeeWei.Add(&c.CanonicalFeeWei, cost)
		seen := false
		for _, past := range r.PastInclusions {
			if past.Block == i.Block && past.Hash == i.Hash {
				seen = true
				break
			}
		}
		if !seen && i.External {
			_, closer, err := m.db.Get(orphanKey(*i))
			if err == nil {
				return closer.Close()
			}
			if !errors.Is(err, pebble.ErrNotFound) {
				return err
			}
		}
		if !seen {
			c.Inclusion++
			c.NetworkFeeWei.Add(&c.NetworkFeeWei, cost)
			if i.DAOverReserveWei != nil && i.DAOverReserveWei.Sign() > 0 {
				c.DAOverrun++
			}
		}
	}
	return nil
}

type Snapshot struct {
	Frozen            *Freeze        `json:"frozen,omitempty"`
	Sender            common.Address `json:"sender"`
	ChainID           string         `json:"chainId"`
	NextNonce         uint64         `json:"nextNonce"`
	Pending           uint64         `json:"pendingNonces"`
	Oldest            time.Time      `json:"oldest"`
	PendingAboveGap   uint64         `json:"pendingAboveGap,omitempty"`
	SignLimitError    error          `json:"-"`
	PendingRecord     *PublicRecord  `json:"pending,omitempty"`
	ReservedWei       string         `json:"reservedWei"`
	DailyRemainingWei string         `json:"dailyRemainingWei,omitempty"`
	Counters          Counters       `json:"-"`
}

func (m *Manager) Snapshot(day uint64, daily *big.Int) (Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Snapshot{Sender: m.domain.Sender, ChainID: m.domain.ChainID.String()}
	n, err := m.nextNonce()
	if err != nil {
		return s, err
	}
	s.Frozen, err = m.Frozen()
	if err != nil {
		return s, err
	}
	s.NextNonce = n
	amount := new(big.Int)
	err = m.eachPending(n, func(nonce uint64, r Record) {
		if nonce == n && len(r.Versions) > 0 {
			pub := r.Public()
			s.PendingRecord = &pub
			// Peer coverage can stop publication retries while the local
			// account is still blocked by an unsigned request.
			if r.Intent.Publication != nil {
				s.SignLimitError = r.Versions[len(r.Versions)-1].CheckSignLimit(m.Policy)
			}
		} else if s.Pending == 0 && nonce > n {
			s.PendingAboveGap = nonce
		}
		if len(r.Versions) > 0 && (s.Oldest.IsZero() || r.Versions[0].Created.Before(s.Oldest)) {
			s.Oldest = r.Versions[0].Created
		}
		s.Pending++
		amount.Add(amount, r.PendingExposure().OperatingTotalWei)
	})
	if err != nil {
		return s, err
	}
	s.ReservedWei = amount.String()
	if daily != nil && day != 0 {
		spent, err := spendTotal(m.db, dayKey(day))
		if err != nil {
			return s, err
		}
		s.DailyRemainingWei = new(big.Int).Sub(daily, spent.Add(spent, amount)).String()
	}
	s.Counters, err = m.counters()
	s.Counters.SignSeconds = m.signSeconds
	s.Counters.SignErrors = m.signErrors
	return s, err
}
