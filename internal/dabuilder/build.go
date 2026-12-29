// Package dabuilder collects jointly installed Records into immutable Prepared Batches.
package dabuilder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/settlementview"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func Build(ctx context.Context, out io.Writer, db, dir, source, settlement string, through uint64, duration time.Duration, compress, next bool) error {
	if db == "" || dir == "" || through == 0 {
		return errors.New("archive, datadir and through required")
	}
	img, err := genesis.BuildApproved(source, "contracts/out")
	if err != nil {
		return err
	}
	return metisnode.WithOfflineRecords(dir, img, func(records metisnode.OfflineRecords) error {
		a, err := da.OpenArchive(db, false)
		if err != nil {
			return err
		}
		defer func() { _ = a.Close() }()
		schedule := img.Schedule
		cursor, anchor, err := settlementRoute(ctx, settlement, img, a, records.InstalledHeadAt)
		if err != nil {
			return err
		}
		target := cursor.Target
		policy := offlinePolicy(records, through, duration, compress)
		parent := anchor
		if !next {
			parent, err = a.CoveredHead(anchor, target, schedule, func(h uint64) (protocol.Head, error) { return policy.InstalledHead(ctx, h) })
			if err != nil {
				return err
			}
		}
		if through > records.Head().H {
			return errors.New("requested range is not committed")
		}
		for parent.H < through {
			p, err := a.Collect(ctx, parent, target, schedule, policy, policy.ReadInstalled)
			if err != nil {
				return err
			}
			parent, err = records.InstalledHeadAt(p.Manifest.EndHeight)
			if err != nil {
				return err
			}
			if err = json.NewEncoder(out).Encode(p); err != nil {
				return err
			}
			if next {
				break
			}
		}
		return nil
	})
}

func offlinePolicy(records metisnode.OfflineRecords, through uint64, duration time.Duration, compress bool) da.CollectionPolicy {
	return da.CollectionPolicy{
		Opening: records.PublishedOpening, Anchor: records.PublicationAnchor,
		Through: through, MaxWait: duration, Compress: compress,
		InstalledHead: func(_ context.Context, h uint64) (protocol.Head, error) {
			// An archive can be ahead of this offline source. Only heights
			// beyond its tip are absent; errors within its history must surface.
			if h > records.Head().H {
				return protocol.Head{}, nil
			}
			return records.InstalledHeadAt(h)
		},
		ReadInstalled: func(_ context.Context, h uint64) ([]byte, error) { return records.InstalledRecord(h) },
	}
}

func settlementRoute(ctx context.Context, route string, img *genesis.Image, a *da.Archive, installed func(uint64) (protocol.Head, error)) (prepared.Cursor, protocol.Head, error) {
	facts, err := settlementview.Read(ctx, route, img)
	var head protocol.Head
	if err != nil {
		return prepared.Cursor{}, head, err
	}
	v := facts.Anchor
	head, err = installed(v.H)
	if err != nil {
		return prepared.Cursor{}, head, err
	}
	if v.BlockAnchor != head.BlockAnchor() {
		return prepared.Cursor{}, head, errors.New("accepted anchor differs from installed source")
	}
	return prepared.Start(facts.Network, prepared.Target(facts), prepared.Project(facts.AcceptedID, head)), head, a.Bind(facts.Network)
}
