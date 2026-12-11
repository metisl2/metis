// Package dabuilder collects jointly installed Records into immutable Prepared Batches.
package dabuilder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"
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
		a, err := da.OpenArchive(db, false)
		if err != nil {
			return err
		}
		defer func() { _ = a.Close() }()
		domain := protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain)
		target, anchor, err := settlementRoute(ctx, settlement, img, a, records.InstalledHeadAt)
		if err != nil {
			return err
		}
		parent := anchor
		if !next {
			parent, err = a.CoveredHead(anchor, target, domain, records.InstalledHeadAt)
			if err != nil {
				return err
			}
		}
		if through > records.Head().H {
			return errors.New("requested range is not committed")
		}
		readInstalled := func(_ context.Context, h uint64) ([]byte, error) { return records.InstalledRecord(h) }
		policy := da.CollectionPolicy{Through: through, MaxWait: duration, Compress: compress, ReadInstalled: readInstalled}
		for parent.H < through {
			p, err := a.Collect(ctx, parent, target, domain, policy, readInstalled, img.ProfilesAt)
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

func settlementRoute(ctx context.Context, route string, img *genesis.Image, a *da.Archive, installed func(uint64) (protocol.Head, error)) (da.SettlementTarget, protocol.Head, error) {
	facts, err := l1sync.ReadCanonicalSettlement(ctx, route, img)
	var head protocol.Head
	if err != nil {
		return da.SettlementTarget{}, head, err
	}
	v := facts.Head
	head, err = installed(v.H)
	if err != nil {
		return da.SettlementTarget{}, head, err
	}
	if head.H != v.H || head.E != v.E || head.BlockID != v.BlockID || head.ConsensusRoot != v.ConsensusRoot || head.ExecutionHash != v.ExecutionHash || head.ExecutionRoot != v.ExecutionRoot {
		return da.SettlementTarget{}, head, errors.New("accepted anchor differs from installed source")
	}
	return facts.Target(), head, a.Bind(facts.Network)
}
