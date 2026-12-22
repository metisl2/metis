package executorrun

import (
	"context"
	"errors"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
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
	store, ledger, err := c.Store.open(ctx, c.Database)
	if err != nil {
		return err
	}
	defer func() { _ = ledger.Close() }()
	pub := publication.Publisher{Index: index, Image: image, Ledger: ledger, Store: store}
	err = pub.Rebuild(ctx, c.routeWork())
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return publication.Stop(ledger, c.routeWork(), err)
	}
	return err
}
