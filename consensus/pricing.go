package consensus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/state"
)

const basisPoints = 10_000

type FixedBidPrices struct {
	EmptyGwei  uint64 `json:"empty_gwei"`
	FundedGwei uint64 `json:"funded_gwei"`
}

type PoolBidPrices struct {
	Mode           string         `json:"mode"`
	BaseBidGwei    uint64         `json:"base_bid_gwei"`
	ShareBPS       uint64         `json:"share_bps"`
	MinProfitGwei  uint64         `json:"min_profit_gwei"`
	BidReserveGwei uint64         `json:"bid_reserve_gwei"`
	MaxBidGwei     uint64         `json:"max_bid_gwei"`
	Fixed          FixedBidPrices `json:"fixed"`
}

func DefaultPoolBidPrices() PoolBidPrices {
	return PoolBidPrices{Mode: "adaptive", ShareBPS: 7000, Fixed: FixedBidPrices{FundedGwei: 2}}
}

// UnmarshalJSON keeps zero-valued overrides distinct from omitted options.
func (p *PoolBidPrices) UnmarshalJSON(raw []byte) error {
	type prices PoolBidPrices
	cfg := prices(DefaultPoolBidPrices())
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return err
	}
	*p = PoolBidPrices(cfg)
	return p.Validate()
}

func (p PoolBidPrices) Validate() error {
	if (p.Mode != "adaptive" && p.Mode != "fixed") || p.ShareBPS > basisPoints {
		return errors.New("invalid sequencer bid mode or share_bps")
	}
	return nil
}

// BidLimitGwei applies local policy only to new quotes against this parent.
func (p PoolBidPrices) BidLimitGwei(parent *state.BidState, index uint64) uint64 {
	balance := parent.Members[index].BidBalanceGwei
	limit := min(balance-min(balance, p.BidReserveGwei), parent.MaxBid)
	if p.MaxBidGwei != 0 {
		limit = min(limit, p.MaxBidGwei)
	}
	return limit
}

// quote runs once after the last user receipt, before the native award and Hub consumption.
func (p PoolBidPrices) quote(ctx context.Context, parent *state.BidState, index uint64, baseFee *big.Int, txs types.Transactions, receipts types.Receipts) (uint64, error) {
	if err := p.Validate(); err != nil {
		return 0, err
	}
	if len(txs) != len(receipts) {
		return 0, errors.New("transaction and receipt count differ")
	}
	tips := new(big.Int)
	for i, tx := range txs {
		r := receipts[i]
		if r == nil || r.TxHash != tx.Hash() {
			return 0, errors.New("transaction and receipt order differ")
		}
		tip, err := tx.EffectiveGasTip(baseFee)
		if err != nil {
			return 0, err
		}
		tips.Add(tips, tip.Mul(tip, new(big.Int).SetUint64(r.GasUsed)))
	}
	if err := parent.ValidateBid(index, 0); err != nil {
		return 0, err
	}
	remaining := parent.Members[index].BidBalanceGwei
	capGwei := p.BidLimitGwei(parent, index)
	reward := parent.FixedReward
	if parent.Custody.RewardPoolGwei < reward {
		reward = 0
	}
	amount := p.Fixed.EmptyGwei
	if len(txs) > 0 {
		amount = p.Fixed.FundedGwei
	}
	if p.Mode == "adaptive" {
		amount = p.adaptive(tips, reward, capGwei)
	}
	amount = min(amount, capGwei)
	zeroReason := ""
	if amount == 0 {
		switch {
		case remaining == 0:
			zeroReason = "bid_balance"
		case remaining <= p.BidReserveGwei:
			zeroReason = "bid_reserve"
		case parent.MaxBid == 0:
			zeroReason = "protocol_cap"
		case p.Mode == "fixed":
			zeroReason = "fixed_price"
		case tips.Sign() == 0 && p.BaseBidGwei == 0:
			zeroReason = "no_tips"
		default:
			zeroReason = "profit_or_rounding"
		}
	}
	level := slog.LevelInfo
	if remaining == amount {
		level = slog.LevelWarn
	}
	telemetry.Log(ctx, level, "sequencer quote", "mode", p.Mode, "tips_wei", tips.String(), "reward_gwei", reward, "bid_balance_gwei", remaining, "bid_reserve_gwei", p.BidReserveGwei, "bid_limit_gwei", capGwei, "max_bid_gwei", parent.MaxBid, "local_cap_gwei", p.MaxBidGwei, "bid_gwei", amount, "remaining_gwei", remaining-amount, "zero_reason", zeroReason, "balance_limit", amount == remaining, "protocol_limit", amount == parent.MaxBid, "local_limit", p.MaxBidGwei != 0 && amount == p.MaxBidGwei)
	return amount, nil
}

func (p PoolBidPrices) adaptive(tips *big.Int, reward, capGwei uint64) uint64 {
	unit := big.NewInt(params.GWei)
	scale := big.NewInt(basisPoints)
	divisor := new(big.Int).Mul(unit, scale)
	desired := new(big.Int).Mul(new(big.Int).SetUint64(p.BaseBidGwei), divisor)
	desired.Add(desired, new(big.Int).Mul(tips, new(big.Int).SetUint64(p.ShareBPS)))
	profit := new(big.Int).Sub(new(big.Int).SetUint64(reward), new(big.Int).SetUint64(p.MinProfitGwei))
	profit.Mul(profit, unit).Add(profit, tips)
	if profit.Sign() <= 0 {
		return 0
	}
	profit.Mul(profit, scale)
	if desired.Cmp(profit) > 0 {
		desired = profit
	}
	desired.Div(desired, divisor)
	if !desired.IsUint64() {
		return capGwei
	}
	return min(desired.Uint64(), capGwei)
}
