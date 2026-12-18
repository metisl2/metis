package chainview

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// PublishedAnchorAt matches an independently authenticated execution hash against
// the publication installed at H. Consensus-only results inherit their last EL block.
func (n *View) PublishedAnchorAt(height uint64, hash common.Hash) (*protocol.SourcePublication, error) {
	source, err := n.installedPublication(height)
	if err != nil || source == nil || source.ExecutionHash != hash {
		return nil, err
	}
	return source, nil
}

func (n *View) installedPublication(height uint64) (*protocol.SourcePublication, error) {
	if height > n.Head().H {
		return nil, nil
	}
	source, _, err := n.installedSource(height)
	return source, err
}

// installedSource opens the publication installed at a published height and its SSZ input.
func (n *View) installedSource(height uint64) (*protocol.SourcePublication, []byte, error) {
	head, err := n.InstalledHeadAt(height)
	if err != nil {
		return nil, nil, err
	}
	block := n.GetHeader(head.ExecutionHash, head.E)
	if block == nil {
		return nil, nil, errors.New("missing installed execution header")
	}
	source, raw, err := n.OpenExecutionPublication(block)
	if err != nil {
		return nil, nil, err
	}
	source.Head = head
	return source, raw, nil
}

func (n *View) OpenExecutionPublication(block *types.Header) (*protocol.SourcePublication, []byte, error) {
	root, err := n.publicationAt(block)
	if err != nil {
		return nil, nil, err
	}
	raw, err := n.image.ReadAnchorInput(n.cl, root)
	if err != nil {
		return nil, nil, err
	}
	anchor, err := genesis.OpenPublishedAnchor(raw, root)
	if err != nil {
		return nil, nil, err
	}
	var base, blob uint256.Int
	if err := base.UnmarshalSSZ(anchor.BaseFee[:]); err != nil {
		return nil, nil, err
	}
	if err := blob.UnmarshalSSZ(anchor.BlobFee[:]); err != nil {
		return nil, nil, err
	}
	return &protocol.SourcePublication{AnchorRoot: root, BeaconRoot: anchor.BeaconRoot, BeaconSlot: anchor.BeaconSlot, ExecutionNumber: anchor.Origin.BlockNumber, ExecutionHash: anchor.Origin.BlockHash, StateRoot: anchor.Origin.StateRoot, ExecutionTime: anchor.Origin.Timestamp, ForkVersion: anchor.ForkVersion, BaseFee: base.ToBig(), BlobBaseFee: blob.ToBig()}, raw, nil
}

// NextDAQuote derives the next candidate's quote using only the installed parent.
func (n *View) NextDAQuote(height uint64) (*protocol.DAQuote, error) {
	source, err := n.installedPublication(height)
	if err != nil || source == nil {
		return nil, err
	}
	quote, err := n.quoteAfter(source)
	if err != nil {
		return nil, err
	}
	return &quote, nil
}

// DAFeeConfig returns the next candidate's quote and any charge at the installed height.
func (n *View) DAFeeConfig(height uint64) (*protocol.DAFeeConfig, error) {
	next, err := n.NextDAQuote(height)
	if err != nil || next == nil {
		return nil, err
	}
	source := &next.Source
	result := &protocol.DAFeeConfig{DAQuote: *next, SourceLagSeconds: source.Head.Time - min(source.Head.Time, source.ExecutionTime)}
	// CL-only heights inherit the last execution header and incur no charge.
	// The slot binds that distinction even at the first retained CL height.
	header := n.GetHeader(source.Head.ExecutionHash, source.Head.E)
	if header.SlotNumber != nil && *header.SlotNumber == height && height > 0 {
		charged, err := n.NextDAQuote(height - 1)
		if err != nil {
			return nil, err
		}
		result.Charged = charged
	}
	return result, nil
}

func (n *View) quoteAfter(source *protocol.SourcePublication) (protocol.DAQuote, error) {
	native, err := n.backend.NativeAtHead(source.Head)
	if err != nil {
		return protocol.DAQuote{}, err
	}
	consensus, execution := n.image.ProfilesAt(source.Head.H + 1)
	return protocol.DAQuote{Source: *source, Parameters: native.DA, PriceWei: native.DA.Price(source.BaseFee, source.BlobBaseFee), ProtocolProfile: consensus, ExecutionProfile: execution}, nil
}
