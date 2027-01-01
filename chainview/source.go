package chainview

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// PublishedAnchorAt matches an independently authenticated execution hash against
// the publication installed at H. Consensus-only results inherit their last EL block.
func (n *View) PublishedAnchorAt(height uint64, hash common.Hash) (*protocol.SourcePublication, error) {
	source, err := n.InstalledPublication(height)
	if err != nil || source == nil || source.ExecutionHash != hash {
		return nil, err
	}
	return source, nil
}

// InstalledPublication returns the CL publication inherited or installed at H.
func (n *View) InstalledPublication(height uint64) (*protocol.SourcePublication, error) {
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

	return n.sourceAt(head)
}

// sourceAt is installedSource for a caller that holds the head of the height.
func (n *View) sourceAt(head protocol.Head) (*protocol.SourcePublication, []byte, error) {
	block, _, err := n.installedExecutionHeader(head)
	if err != nil {
		return nil, nil, err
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
	return n.OpenPublicationPlan(root)
}

// OpenPublicationPlan opens the specified L1 input. The caller must
// independently bind the plan to a checkpoint or an authenticated producer.
func (n *View) OpenPublicationPlan(root common.Hash) (*protocol.SourcePublication, []byte, error) {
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
	return &protocol.SourcePublication{AnchorRoot: root, BeaconRoot: anchor.BeaconRoot, BeaconSlot: anchor.BeaconSlot, ExecutionNumber: anchor.Origin.BlockNumber, ExecutionHash: anchor.Origin.BlockHash, StateRoot: anchor.Origin.StateRoot, L1ExecutionTime: anchor.Origin.Timestamp, AuthenticationVersion: anchor.Origin.AuthenticationVersion, ForkVersion: anchor.ForkVersion, BaseFee: base.ToBig(), BlobBaseFee: blob.ToBig()}, raw, nil
}

// NextDAQuote derives the next candidate's quote using only the installed parent.
func (n *View) NextDAQuote(height uint64) (*protocol.DAQuote, error) {
	source, err := n.InstalledPublication(height)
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
	result := &protocol.DAFeeConfig{DAQuote: *next, SourceLagSeconds: source.Head.Time - min(source.Head.Time, source.L1ExecutionTime)}
	// CL-only heights inherit the last execution header and incur no charge.
	// At a snapshot anchor the parent needed to prove the charge is
	// outside installed history. The next quote still uses the anchor.
	header := n.GetHeader(source.Head.ExecutionHash, source.Head.E)
	if header.SlotNumber != nil && *header.SlotNumber == height && height != 0 {
		if height == n.HistoryBaseHeight() {
			result.ChargeUnavailable = true
			return result, nil
		}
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
	q := protocol.DAQuote{Source: *source, Parameters: native.DA, PriceWei: new(native.DA.Price(source.BaseFee, source.BlobBaseFee))}
	if source.Head.H < n.Head().H {
		record, err := n.InstalledReplay(source.Head.H + 1)
		if err != nil {
			return protocol.DAQuote{}, err
		}
		q.ExecutionTime = record.Header.ExecutionTime
		q.ProtocolVersion, err = n.image.Schedule.RequireVersion(q.ExecutionTime)
		return q, err
	}
	q.Predicted = true
	header := n.GetHeader(source.Head.ExecutionHash, source.Head.E)
	openTime := source.Head.Time
	if now := time.Now().Unix(); now >= 0 {
		openTime = max(openTime, uint64(now))
	}
	q.ExecutionTime, err = protocol.ExecutionTime(header.Time, openTime)
	if err == nil {
		q.ProtocolVersion = n.image.Schedule.VersionAt(q.ExecutionTime)
		_, err = n.image.Schedule.RequireVersion(q.ExecutionTime)
	}
	if err != nil {
		q.PredictionError = err.Error()
		q.PriceWei = nil
	}
	return q, nil
}
