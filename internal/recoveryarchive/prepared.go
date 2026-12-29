package recoveryarchive

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// ReleasePrepared checks an exclusive node and Prepared archive before ending
// this target's custody of a completed Batch, including a competing partition.
func ReleasePrepared(ctx context.Context, img *genesis.Image, n *node.Node, a *da.Archive, route, archives string, id common.Hash, window uint64, open da.OpenNativeArchives) error {
	f, instance, err := n.SignatureReleaseCheckpoint()
	if err != nil {
		return err
	}
	dest, err := jsonfile.Read[checkpoint.AcceptedRoute](route)
	if err != nil || dest.Instance != instance || dest.Network != img.NetworkInstanceID() {
		return errors.Join(err, errors.New("release checkpoint belongs to a different settlement route"))
	}
	p, err := a.Get(id)
	if err != nil {
		return err
	}
	if p.Manifest.EndHeight > f.Head.H || n.Head().H-p.Manifest.EndHeight < window {
		return errors.New("prepared batch outside local signature release window")
	}
	if err := n.CheckSignaturePins(p.Manifest.StartHeight, p.Manifest.EndHeight); err != nil {
		return err
	}
	pair, err := jsonfile.Read[[]da.RecoveryArchive](archives)
	if err != nil {
		return err
	}
	for i := range pair {
		if pair[i].Root != "" && !filepath.IsAbs(pair[i].Root) {
			pair[i].Root = filepath.Join(filepath.Dir(archives), pair[i].Root)
		}
	}
	audit := func(p da.Prepared, compare da.ComparePrepared) (da.RecoveryCoverage, error) {
		recovered, err := verifyPair(ctx, img, route, pair, f, n.History(), n.HaltFromRecovery, func(domain string, restored *node.History) error {
			if err := n.History().ComparePrepared(ctx, restored, p); err != nil {
				return err
			}
			parent, err := restored.Records().InstalledHeadAt(p.Manifest.StartHeight - 1)
			if err != nil {
				return err
			}
			return compare(domain, parent, restored.Records().InstalledPublicReplay)
		})
		if err != nil {
			return da.RecoveryCoverage{}, err
		}
		return recovered.Coverage, nil
	}
	authority := img.SourceAuthority()
	target := da.SettlementTarget{ChainID: authority.Chain.ChainID.String(), GenesisHash: authority.Genesis, Address: dest.Address, Instance: dest.Instance}
	return a.ReleasePreparedInputs(ctx, id, target, installedProjection(n), audit, open)
}

// An explicit gap is valid for a finalized observer. Opening the stored
// row still rejects an absent or corrupt original without that marker.
func installedProjection(n *node.Node) da.ReplayReader {
	records := n.Records()
	return func(h uint64) (protocol.PublicReplay, error) {
		row, err := records.InstalledReplay(h)
		return row.Public(), err
	}
}
