// Package dabuilder collects jointly installed Records into immutable Prepared Batches.
package dabuilder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/metisl2/metis/chainview"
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
	return metisnode.WithOfflineRecords(dir, img, func(records chainview.Records) error {
		records = records.WithContext(ctx)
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
		if through > records.Head().H {
			return errors.New("requested range is not committed")
		}
		readInstalled := func(ctx context.Context, h uint64) ([]byte, error) {
			data, err := records.WithContext(ctx).InstalledRecord(h)
			if errors.Is(err, chainview.ErrSignedRecordUnavailable) {
				return nil, fmt.Errorf("signed record at H%d: %w, use an Archive", h, err)
			}
			return data, err
		}
		policy := da.CollectionPolicy{Through: through, MaxWait: duration, Compress: compress, ReadInstalled: readInstalled}
		return buildRange(ctx, out, a, schedule, anchor, cursor.Target, policy, records.InstalledHeadAt, next)
	})
}

func buildRange(ctx context.Context, out io.Writer, a *da.Archive, schedule protocol.Schedule, anchor protocol.Head, target da.SettlementTarget, policy da.CollectionPolicy, installed func(uint64) (protocol.Head, error), next bool) error {
	policy.InstalledHead = func(_ context.Context, h uint64) (protocol.Head, error) { return installed(h) }
	// A proof-backed height may lack its original signatures. Only an
	// optional repair can skip it. Fresh reads and selected retries must
	// preserve the source's height-specific diagnostic.
	required := policy.ReadInstalled
	policy.ReadInstalled = func(ctx context.Context, h uint64) ([]byte, error) {
		raw, err := required(ctx, h)
		if errors.Is(err, chainview.ErrSignedRecordUnavailable) {
			return nil, nil
		}
		return raw, err
	}
	parent, first, err := a.ResumeRange(ctx, anchor, target, schedule, installed, policy, next)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	if first != nil {
		return encoder.Encode(first)
	}
	for parent.H < policy.Through {
		var chain []da.Prepared
		if !next {
			chain, err = a.SelectFrozenChain(ctx, parent, target, schedule, policy)
			if err != nil {
				return err
			}
		}
		if len(chain) > 0 {
			for _, p := range chain {
				if err := encoder.Encode(p); err != nil {
					return err
				}
			}
			parent, err = installed(chain[len(chain)-1].Manifest.EndHeight)
			if err != nil {
				return err
			}
			continue
		}
		p, err := a.Collect(ctx, parent, target, schedule, policy, required)
		if err != nil {
			return err
		}
		parent, err = installed(p.Manifest.EndHeight)
		if err != nil {
			return err
		}
		if err = encoder.Encode(p); err != nil {
			return err
		}
		if next {
			break
		}
	}
	return nil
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
