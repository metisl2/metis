package executorrun

import (
	"context"
	"errors"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
)

func Rebuild(ctx context.Context, config string) error {
	cfg, err := jsonfile.Read[struct{ Proof *proofConfig }](config)
	if err != nil {
		return err
	}
	if cfg.Proof == nil {
		return errors.New("missing proof service configuration")
	}
	c := cfg.Proof
	image, err := genesis.BuildApproved(c.Network, c.Contracts)
	if err != nil {
		return err
	}
	index, err := indexer.OpenReadOnly(c.Database)
	if err != nil {
		return err
	}
	defer func() { _ = index.Close() }()
	stores, ledger, err := c.Stores.open(ctx, c.Database)
	if err != nil {
		return err
	}
	defer func() { _ = ledger.Close() }()
	return publication.Rebuild(ctx, index, ledger, stores, frozenRoute(c.routeWork(), image))
}
