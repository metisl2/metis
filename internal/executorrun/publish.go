package executorrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cockroachdb/pebble/v2"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
)

func (c proofConfig) routeWork() string {
	if c.EvidenceWork != "" {
		return c.EvidenceWork
	}
	return filepath.Dir(c.Network)
}

type storeConfig struct {
	Region, Endpoint, Bucket string
}

func (r storeConfig) open(ctx context.Context, db string) (publication.Store, *pebble.DB, error) {
	var store publication.Store
	if r.Bucket == "" {
		return store, nil, errors.New("missing S3 publication bucket")
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(r.Region))
	if err != nil {
		return store, nil, err
	}
	store = publication.Store{Bucket: r.Bucket, Client: s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = true
		if r.Endpoint != "" {
			o.BaseEndpoint = aws.String(r.Endpoint)
		}
	})}
	ledger, err := pebble.Open(filepath.Clean(db)+".publication", &pebble.Options{})
	if err != nil {
		return store, nil, err
	}
	// Bind cursors after the SDK resolves environment and profile overrides.
	// Keep nil (regional S3) distinct from an unresolved empty endpoint.
	opts := store.Client.Options()
	target, _ := json.Marshal(struct {
		Region   string
		Endpoint *string
		Bucket   string
	}{opts.Region, opts.BaseEndpoint, store.Bucket})
	b, c, err := ledger.Get([]byte("stores"))
	if errors.Is(err, pebble.ErrNotFound) {
		err = ledger.Set([]byte("stores"), target, pebble.Sync)
	} else if err == nil {
		match := bytes.Equal(b, target)
		_ = c.Close()
		if !match {
			err = errors.New("publication ledger belongs to a different store")
		}
	}
	if err == nil {
		err = publication.CheckConflict(ledger)
	}
	if err != nil {
		_ = ledger.Close()
		return store, nil, err
	}
	return store, ledger, nil
}

// Publish publishes an indexed Outbox against the selected frozen route.
func Publish(ctx context.Context, db, stage, manifest, region, work, network, contracts string, endpoint, bucket string, height uint64, repair bool) error {
	m, err := jsonfile.Read[publication.Manifest](manifest)
	if err != nil {
		return err
	}
	idx, err := indexer.Open(db)
	if err != nil {
		return err
	}
	defer func() { _ = idx.Close() }()
	store, ledger, err := (storeConfig{region, endpoint, bucket}).open(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = ledger.Close() }()
	if work == "" {
		work = filepath.Dir(manifest)
	}
	image, err := genesis.BuildApproved(network, contracts)
	if err != nil {
		return err
	}
	t := publication.Task{Manifest: m, Stage: stage, Height: height}
	pub := publication.Publisher{Index: idx, Image: image, Ledger: ledger, Store: store}
	if repair {
		err = pub.RepairPermanent(ctx, work, t)
	} else {
		err = publication.RunTask(ctx, ledger, t, func(ctx context.Context, t publication.Task) error {
			return pub.PublishPermanent(ctx, work, t)
		})
	}
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return publication.Stop(ledger, m.RootRef.Hex(), err)
	}
	return err
}
