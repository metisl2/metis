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

type replicas struct {
	Region             string
	Endpoints, Buckets [2]string
}

func (r replicas) open(ctx context.Context, db string) ([2]publication.Store, *pebble.DB, error) {
	var stores [2]publication.Store
	if r.Buckets[0] == "" || r.Buckets[1] == "" || (r.Endpoints[0] == r.Endpoints[1] && r.Buckets[0] == r.Buckets[1]) {
		return stores, nil, errors.New("provide distinct origin and mirror buckets or endpoints")
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(r.Region))
	if err != nil {
		return stores, nil, err
	}
	for i := range stores {
		stores[i] = publication.Store{Bucket: r.Buckets[i], Client: s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.UsePathStyle = true
			if r.Endpoints[i] != "" {
				o.BaseEndpoint = aws.String(r.Endpoints[i])
			}
		})}
	}
	ledger, err := pebble.Open(filepath.Clean(db)+".publication", &pebble.Options{})
	if err != nil {
		return stores, nil, err
	}
	targets, _ := json.Marshal([2][2]string{{r.Endpoints[0], r.Buckets[0]}, {r.Endpoints[1], r.Buckets[1]}})
	b, c, err := ledger.Get([]byte("stores"))
	if errors.Is(err, pebble.ErrNotFound) {
		err = ledger.Set([]byte("stores"), targets, pebble.Sync)
	} else if err == nil {
		match := bytes.Equal(b, targets)
		_ = c.Close()
		if !match {
			err = errors.New("publication ledger belongs to different stores")
		}
	}
	if err == nil {
		err = checkConflict(ledger)
	}
	if err != nil {
		_ = ledger.Close()
		return stores, nil, err
	}
	return stores, ledger, nil
}

// Publish publishes an indexed Outbox against the selected frozen route.
func Publish(ctx context.Context, db, stage, manifest, region, work, network, contracts string, urls, buckets [2]string, height uint64, repair bool) error {
	m, err := jsonfile.Read[publication.Manifest](manifest)
	if err != nil {
		return err
	}
	idx, err := indexer.Open(db)
	if err != nil {
		return err
	}
	defer func() { _ = idx.Close() }()
	stores, ledger, err := (replicas{region, urls, buckets}).open(ctx, db)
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
	err = publication.RunTask(ctx, ledger, t, func(ctx context.Context, t publication.Task) error {
		return publication.Publish(ctx, idx, t.Height, t.Stage, t.Manifest, ledger, stores, repair, frozenRoute(work, image))
	})
	if errors.Is(err, l1source.ErrFinalityConflict) {
		return stopPublication(ledger, m.RootRef.Hex(), err)
	}
	return err
}
