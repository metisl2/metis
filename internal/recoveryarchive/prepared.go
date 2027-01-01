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
)

// ReleasePrepared checks an exclusive node and Prepared archive before ending
// this target's custody of a completed Batch, including a competing partition.
func ReleasePrepared(ctx context.Context, img *genesis.Image, n *node.Node, a *da.Archive, route, archives string, id common.Hash, window uint64) error {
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
	covered, err := da.VerifyRecoveryPair(pair, f, func(a da.RecoveryArchive) (da.SettledManifests, error) {
		return Verify(ctx, img, route, a.Root, f, n)
	})
	if err != nil {
		return err
	}
	authorize := func() error {
		return n.CheckSignatureRelease(ctx, p.Manifest.StartHeight, p.Manifest.EndHeight, instance)
	}
	if err := authorize(); err != nil {
		return err
	}
	authority := img.SourceAuthority()
	target := da.SettlementTarget{ChainID: authority.Chain.ChainID.String(), GenesisHash: authority.Genesis, Address: dest.Address, Instance: dest.Instance}
	return a.ReleasePreparedSignatures(ctx, id, target, covered, n.Records().WithContext(ctx).InstalledReplay, authorize)
}
