package l1source

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

const requestTimeout = 20 * time.Second

// Request bounds one Ethereum RPC operation by the caller's deadline and
// the reference endpoint timeout.
func Request(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return fn(ctx)
}

func (r Reference) OpenExecution(ctx context.Context) (*ethclient.Client, error) {
	var el *ethclient.Client
	err := Request(ctx, func(ctx context.Context) error {
		var err error
		el, err = ethclient.DialContext(ctx, r.ExecutionURL)
		return err
	})
	return el, err
}

func ExecutionHeader(ctx context.Context, el *ethclient.Client, n uint64) (*types.Header, error) {
	var h *types.Header
	err := Request(ctx, func(ctx context.Context) error {
		var err error
		h, err = el.HeaderByNumber(ctx, new(big.Int).SetUint64(n))
		return err
	})
	return h, err
}
