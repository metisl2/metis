package txmanager

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

type RecoveryConfig struct {
	PollInterval, BalanceInterval, StaleAfter, BumpCooldown, RPCTimeout     string
	PriceBumpPercent, MaxAutoReplacements, MaxRebroadcasts, MaxSignAttempts *uint64
}

func (c RecoveryConfig) Policy(blob bool) (Policy, error) {
	p := Defaults(blob)
	for _, f := range []struct {
		s string
		d *time.Duration
	}{{c.StaleAfter, &p.StaleAfter}, {c.BumpCooldown, &p.BumpCooldown}, {c.PollInterval, &p.PollInterval}, {c.BalanceInterval, &p.BalanceInterval}, {c.RPCTimeout, &p.RPCTimeout}} {
		if f.s == "" {
			continue
		}
		d, e := time.ParseDuration(f.s)
		if e != nil || d <= 0 {
			return p, errors.New("positive recovery duration with units required")
		}
		*f.d = d
	}
	if c.MaxAutoReplacements != nil {
		p.MaxAutoReplacements = *c.MaxAutoReplacements
	}
	if c.MaxRebroadcasts != nil {
		p.MaxRebroadcasts = *c.MaxRebroadcasts
	}
	if c.MaxSignAttempts != nil {
		p.MaxSignAttempts = *c.MaxSignAttempts
	}
	if c.PriceBumpPercent != nil {
		p.PriceBumpPercent = max(p.PriceBumpPercent, *c.PriceBumpPercent)
	}
	if p.MaxSignAttempts == 0 {
		return p, errors.New("MaxSignAttempts must be positive")
	}
	return p, nil
}

func (p Policy) Dial(ctx context.Context, endpoint string) (*ethclient.Client, error) {
	client, e := rpc.DialOptions(ctx, endpoint, rpc.WithHTTPClient(&http.Client{Timeout: p.RPCTimeout}))
	if e != nil {
		return nil, errors.New("worker RPC unavailable")
	}
	return ethclient.NewClient(client), nil
}

var ErrArchive = errors.New("required archive unavailable")

const (
	reasonHistoryConflict = "history_conflict"
	reasonUnknownNonce    = "unknown_nonce"
)

func Reason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrSignAttemptsExhausted):
		return "sign_attempts_exhausted"
	case errors.Is(err, ErrArchive):
		return "archive"
	case errors.Is(err, ErrUnattributedPending):
		return "unattributed_pending"
	case errors.Is(err, ErrUnknownNonce):
		return reasonUnknownNonce
	case errors.Is(err, ErrReorg):
		return reasonHistoryConflict
	case errors.Is(err, ErrDaily):
		return "daily_budget"
	case errors.Is(err, ErrCumulative):
		return "authorization_budget"
	case errors.Is(err, ErrBalance):
		return "balance"
	case errors.Is(err, ErrBudget):
		return "budget"
	case errors.Is(err, ErrFeeCap):
		return "fee_cap"
	default:
		return "unavailable"
	}
}
