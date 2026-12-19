package protocol

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

// DAParameters are the five native pricing fields authenticated by the parent CL root.
type DAParameters struct{ BlobWeight, ExecutionWeight, Rate, Minimum, Maximum uint64 }

// Price evaluates the V1 §3.9.2 formula on authenticated inputs.
func (p DAParameters) Price(baseFee, blobBaseFee *big.Int) uint64 {
	const precision uint64 = 1_000_000
	n := new(big.Int).Mul(baseFee, new(big.Int).SetUint64(p.ExecutionWeight))
	n.Add(n, new(big.Int).Mul(blobBaseFee, new(big.Int).SetUint64(p.BlobWeight)))
	n.Mul(n, new(big.Int).SetUint64(p.Rate))
	scale := new(big.Int).SetUint64(precision * precision)
	n.Add(n, new(big.Int).Sub(scale, big.NewInt(1)))
	n.Div(n, scale)
	if !n.IsUint64() {
		return p.Maximum
	}
	return min(p.Maximum, max(p.Minimum, n.Uint64()))
}

// SourcePublication identifies the Ethereum execution anchor published at a common head.
type SourcePublication struct {
	Head                        Head
	AnchorRoot, BeaconRoot      common.Hash
	BeaconSlot, ExecutionNumber uint64
	ExecutionHash, StateRoot    common.Hash
	L1ExecutionTime             uint64
	AuthenticationVersion       common.Hash
	ForkVersion                 [4]byte
	BaseFee, BlobBaseFee        *big.Int
}

// DAQuote identifies the execution rules and parent state that fix one candidate's price.
type DAQuote struct {
	ProtocolVersion ProtocolVersion
	ExecutionTime   uint64
	Predicted       bool
	PredictionError string `json:",omitempty"`
	Source          SourcePublication
	Parameters      DAParameters
	PriceWei        *uint64 `json:",omitempty"`
}

type DAFeeConfig struct {
	DAQuote
	// Charged is present only for a NORMAL with an installed parent.
	Charged           *DAQuote
	ChargeUnavailable bool `json:",omitempty"`
	SourceLagSeconds  uint64
}
