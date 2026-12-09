package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// Export verified range inputs for the development verifier fixture.
func rangeCommand(db, dir, source *string) *cobra.Command {
	cmd := &cobra.Command{Use: "range-input BATCH", Args: cobra.ExactArgs(1)}
	route := cmd.Flags().String("route", "", "approved Ethereum settlement route")
	_ = cmd.MarkFlagRequired("route")
	blobFile := cmd.Flags().String("blobs", "", "write verified blobs in manifest order")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		var id common.Hash
		if err := id.UnmarshalText([]byte(args[0])); err != nil {
			return err
		}
		return exportRange(cmd.Context(), cmd.OutOrStdout(), *db, *dir, *source, *route, *blobFile, id)
	}
	return cmd
}

func exportRange(ctx context.Context, out io.Writer, db, dir, source, route, blobFile string, id common.Hash) error {
	img, err := genesis.BuildApproved(source, "contracts/out")
	if err != nil {
		return err
	}
	n, err := metisnode.OpenNode(dir, img)
	if err != nil {
		return err
	}
	defer func() { _ = n.Close() }()
	a, err := da.OpenArchive(db, true)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	p, err := a.Get(id)
	if err != nil {
		return err
	}
	m := p.Manifest
	view, err := readSettlementView(ctx, route, source)
	if err != nil {
		return err
	}
	if view.Network != m.NetworkInstanceID {
		return errors.New("settlement target is for a different Metis network")
	}
	blobs, openings, err := rangeOpenings(a, p, view.Instance)
	if err != nil {
		return err
	}
	records, err := da.RecoverBatch(m, blobs, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain), img.ProfilesAt)
	if err != nil {
		return err
	}
	facts, err := rangeFacts(n, m, records)
	if err != nil {
		return err
	}
	parent, err := n.Records().InstalledHeadAt(m.StartHeight - 1)
	if err != nil {
		return err
	}
	post, err := n.Records().InstalledHeadAt(m.EndHeight)
	if err != nil {
		return err
	}
	if parent != p.Parent || post.BlockID != m.LastBlockID {
		return errors.New("prepared anchors differ from installed replay")
	}
	if blobFile != "" {
		var raw bytes.Buffer
		raw.Grow(len(blobs) * len(kzg4844.Blob{}))
		for i := range blobs {
			raw.Write(blobs[i][:])
		}
		if err := os.WriteFile(blobFile, raw.Bytes(), 0600); err != nil {
			return err
		}
	}
	parentBox, err := n.InstalledOutbox(parent)
	if err != nil {
		return err
	}
	postBox, err := n.InstalledOutbox(post)
	if err != nil {
		return err
	}
	packed := make(hexutil.Bytes, 0, len(openings)*da.PackedOpeningBytes)
	for _, o := range openings {
		record := da.PackOpening(o.Z, o.Y, o.Commitment, o.Proof)
		packed = append(packed, record[:]...)
	}
	return json.NewEncoder(out).Encode(struct {
		Prepared                 da.Prepared
		Target                   da.SettlementTarget
		Parent, Post             protocol.Head
		ParentOutbox, PostOutbox protocol.OutboxCheckpoint
		Openings                 []opening
		PackedOpenings           hexutil.Bytes
		Facts                    []fact
	}{p, view.SettlementTarget, parent, post, parentBox, postBox, openings, packed, facts})
}

type opening struct {
	Z, Y       common.Hash
	Commitment kzg4844.Commitment
	Proof      kzg4844.Proof
}
type fact struct {
	Slot                      uint64
	BeaconRoot, ExecutionHash common.Hash
}

func rangeOpenings(a *da.Archive, p da.Prepared, instance common.Hash) ([]kzg4844.Blob, []opening, error) {
	m := p.Manifest
	blobs := make([]kzg4844.Blob, len(p.BlobVersionedHashes))
	openings := make([]opening, len(blobs))
	for i := range blobs {
		blob, err := a.Blob(p.ID, uint32(i))
		if err != nil {
			return nil, nil, err
		}
		blobs[i] = blob
		pos := da.Position{Network: protocol.NetworkInstanceID(m.NetworkInstanceID), Settlement: instance, Batch: p.ID, Index: uint32(i)}
		c, proof, y, err := pos.Opening(&blob)
		if err != nil {
			return nil, nil, err
		}
		openings[i] = opening{common.Hash(pos.Challenge(&blob, p.BlobVersionedHashes[i])), common.Hash(y), c, proof}
	}

	return blobs, openings, nil
}
func rangeFacts(n *metisnode.Node, m da.BatchManifest, records []protocol.ReplayRecord) ([]fact, error) {
	var facts []fact
	for i := range records {
		decoded := &records[i]
		inputs, err := n.Records().InstalledReplay(m.StartHeight + uint64(i))
		if err != nil {
			return nil, err
		}
		expected, err := protocol.MarshalSSZ(&inputs)
		if err != nil {
			return nil, err
		}
		actual, err := protocol.MarshalSSZ(decoded)
		if err != nil || !bytes.Equal(expected, actual) {
			return nil, errors.Join(err, errors.New("replay inputs differ from installed history"))
		}
		input, err := n.SourceInput(decoded.Open.PublicationPlan)
		if err != nil {
			return nil, err
		}
		candidate, err := genesis.OpenPublishedAnchor(input, decoded.Open.PublicationPlan)
		if err != nil {
			return nil, err
		}
		config, err := n.InstalledView().DAFeeConfig(decoded.Open.Parent.H)
		if err != nil {
			return nil, err
		}
		for _, f := range []fact{{candidate.BeaconSlot, candidate.BeaconRoot, candidate.Origin.BlockHash}, {config.Source.BeaconSlot, config.Source.BeaconRoot, config.Source.ExecutionHash}} {
			if !slices.Contains(facts, f) {
				facts = append(facts, f)
			}
		}
	}

	return facts, nil
}
