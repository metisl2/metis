package bridgeclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/protocol/bridge"
)

type appliedOrigin struct {
	number          uint64
	hash, state, id common.Hash
}

// Resolve the projection at the same Metis hash used for cache reads, fee
// estimation and simulation. An origin from a previous plan may have expired.
func (v walletView) applied(ctx context.Context) (appliedOrigin, error) {
	var o appliedOrigin
	latest := abimethod.Selector("latest()")
	raw, err := v.read(ctx, genesis.OriginAddress(), latest[:])
	if err != nil {
		return o, err
	}
	if len(raw) != 192 || !bytes.Equal(raw[128:160], v.domain.TargetNetworkInstanceId[:]) || new(big.Int).SetBytes(raw[:32]).BitLen() > 64 || new(big.Int).SetBytes(raw[32:64]).BitLen() > 64 {
		return o, errors.New("wrong Ethereum origin")
	}
	o.number = binary.BigEndian.Uint64(raw[24:32])
	o.hash, o.state = common.Hash(raw[64:96]), common.Hash(raw[96:128])
	o.id = crypto.Keccak256Hash(common.RightPadBytes([]byte("METIS_L1_ORIGIN"), 32), raw[128:192], raw[:32], raw[64:128], raw[32:64])
	return o, nil
}

// AppliedClient uses a local index rebuilt by SyncEthereum from verified
// receipts. Historical openings can be fetched from an Ethereum archive node.
type AppliedClient struct {
	Wallet
	Index         *indexer.Index
	EnvelopeBytes int64
}

func (c AppliedClient) PrepareExecution(ctx context.Context, ranges []Range, payer common.Address, terms Terms, gasFloor uint64, requireAll bool) (ActionPlan, error) {
	return c.delivery(ctx, ranges, payer, terms, ExecutionOptions{GasFloor: gasFloor, RequireAll: requireAll})
}

func (c AppliedClient) PrepareCancellation(ctx context.Context, one Range, payer common.Address, terms Terms) (ActionPlan, error) {
	if one.Count != 1 {
		return ActionPlan{}, errors.New("expected one cancellation")
	}
	return c.delivery(ctx, []Range{one}, payer, terms, ExecutionOptions{Cancel: true})
}

func (c AppliedClient) delivery(ctx context.Context, ranges []Range, payer common.Address, terms Terms, options ExecutionOptions) (ActionPlan, error) {
	var plan ActionPlan
	if c.Index == nil || c.Network == nil {
		return plan, errors.New("missing verified Ethereum index or approved network")
	}
	if err := terms.validate(payer); err != nil {
		return plan, err
	}
	_, domain, capacity, _ := c.Network.HubProfile()
	parts, err := splitRanges(ranges, capacity)
	if err != nil {
		return plan, err
	}
	for _, part := range parts {
		if part.RootRef != (common.Hash{}) {
			return plan, errors.New("unexpected static reference for Ethereum origin")
		}
	}
	v, err := c.pin(ctx, bridge.MetisToEthereum)
	if err != nil {
		return plan, err
	}
	o, err := v.applied(ctx)
	if err != nil {
		return plan, err
	}
	snapshot, err := c.Index.EthereumAt(o.number)
	if err != nil {
		return plan, err
	}
	source, err := domain.Hash()
	if err != nil {
		return plan, err
	}
	if !snapshot.Deployed || snapshot.BlockHash != o.hash || snapshot.StateRoot != o.state || snapshot.Root.SourceDomain != source || snapshot.Root.EpochCapacity != capacity {
		return plan, errors.New("indexed Ethereum receipts do not match Applied origin")
	}
	opened := make(map[uint64]bridge.RootInput)
	var segments []bridge.Segment
	var ids []common.Hash
	remaining := c.EnvelopeBytes
	for _, part := range parts {
		epoch := part.StartNonce / capacity
		root, ok := opened[epoch]
		if !ok {
			root, err = c.authority(ctx, v, o, source, epoch)
			if err != nil {
				return plan, err
			}
			opened[epoch] = root
		}
		input, messageIDs, err := c.members(ctx, domain, part, root.Identity, &remaining)
		if err != nil {
			return plan, err
		}
		ids = append(ids, messageIDs...)
		segments = append(segments, bridge.Segment{Root: root, Range: input})
	}
	data, err := encodeSegments(segments, options)
	if err != nil {
		return plan, err
	}
	plan, err = v.finish(ctx, payer, v.dispatcher, new(big.Int), data, terms)
	if err != nil {
		return ActionPlan{}, err
	}
	plan.MessageIDs = ids
	return plan, nil
}

func (c AppliedClient) authority(ctx context.Context, v walletView, o appliedOrigin, source common.Hash, epoch uint64) (bridge.RootInput, error) {
	var root bridge.RootInput
	r, _, err := c.Index.EpochAt(source, epoch, o.number)
	if err != nil {
		return root, err
	}
	if err := r.Validate(); err != nil {
		return root, err
	}
	if r.SourceDomain != source || r.Epoch != epoch || r.EpochCapacity != v.profile.EpochCapacity {
		return root, errors.New("indexed Epoch identity mismatch")
	}
	root.Identity = r
	raw, err := v.read(ctx, v.dispatcher, bridge.RootAuthenticationCall(r.RootGlobalCount, r.Root))
	if err != nil {
		return root, err
	}
	cached, _, err := bridge.DecodeRootAuthentication(raw)
	if err != nil || cached {
		return root, err
	}
	proved, opening, err := c.Index.HistoricalEthereumOpening(ctx, c.Ethereum, c.Network, o.number, source, epoch)
	if err != nil {
		return root, err
	}
	if proved != r {
		return root, errors.New("historical opening belongs to another Ethereum root")
	}
	root.AuthenticationEvidence, err = bridge.AppliedProof(o.id, opening.Account, opening.CountProof, opening.RootProof)
	return root, err
}

func (c AppliedClient) members(ctx context.Context, domain bridge.SourceDomain, part Range, r bridge.RootIdentity, remaining *int64) (bridge.RangeInput, []common.Hash, error) {
	source, epoch := r.SourceDomain, r.Epoch
	var ids []common.Hash

	if part.StartNonce < r.EpochStartNonce || part.StartNonce >= r.RootGlobalCount || part.Count > r.RootGlobalCount-part.StartNonce {
		return bridge.RangeInput{}, nil, errRootCoverage
	}
	input := bridge.RangeInput{StartNonce: part.StartNonce}
	var leaves []common.Hash
	for n := part.StartNonce; n < part.StartNonce+part.Count; n++ {
		if err := ctx.Err(); err != nil {
			return bridge.RangeInput{}, nil, err
		}
		raw, err := c.Index.Envelope(source, n)
		if err != nil {
			return bridge.RangeInput{}, nil, err
		}
		if int64(len(raw)) > *remaining {
			return bridge.RangeInput{}, nil, errEnvelopeBudget
		}
		*remaining -= int64(len(raw))
		_, commitments, err := bridge.DecodeAppended(domain, n, raw)
		if err != nil {
			return bridge.RangeInput{}, nil, err
		}
		input.Envelopes = append(input.Envelopes, raw)
		leaves = append(leaves, commitments.Leaf)
		ids = append(ids, commitments.MessageID)
	}
	aux, err := imt.ProofFromTiles(r.Root, r.EpochCount, part.StartNonce-r.EpochStartNonce, leaves, func(t imt.Tile) ([]byte, error) { return c.Index.Tile(source, epoch, r.EpochCount, t.Level, t.Index) })
	if err != nil {
		return bridge.RangeInput{}, nil, err
	}
	for _, hash := range aux {
		input.AuxiliaryHashes = append(input.AuxiliaryHashes, hash)
	}

	return input, ids, nil
}
