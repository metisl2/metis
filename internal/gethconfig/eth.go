// Package gethconfig defines the execution settings Metis passes to Geth components.
package gethconfig

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/eth/gasprice"
	"github.com/ethereum/go-ethereum/params"
)

const MaxLogFilterAddresses = 100

// GasPriceFallback is the initial tip in wei before the oracle has samples.
var GasPriceFallback = big.NewInt(1_000_000)

var GasPriceOracle = gasprice.Config{
	Blocks:           20,
	Percentile:       60,
	MaxHeaderHistory: 1024,
	MaxBlockHistory:  1024,
	MaxPrice:         big.NewInt(params.GWei),
	IgnorePrice:      big.NewInt(2),
}

var TxPool = legacypool.Config{
	Journal:      "",
	Rejournal:    time.Hour,
	PriceLimit:   1,
	PriceBump:    10,
	AccountSlots: 16,
	GlobalSlots:  16384,
	AccountQueue: 64,
	GlobalQueue:  4096,
	Lifetime:     time.Hour,
}
