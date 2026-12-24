package bridgeclient

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol/bridge"
)

func batchCalldata(ranges []selection, options ExecutionOptions) ([]byte, error) {
	var segments []bridge.Segment
	opened := make(map[bridge.RootIdentity]bridge.RootInput)
	for _, p := range ranges {
		part := bridge.RangeInput{StartNonce: p.StartNonce, Envelopes: bridge.ABIByteSlices(p.Envelopes)}
		for _, h := range p.Aux {
			part.AuxiliaryHashes = append(part.AuxiliaryHashes, h)
		}
		root, ok := opened[p.Identity]
		if !ok {
			proof := p.auth.opening
			var err error
			root.Identity = p.Identity
			if proof.AcceptedID != (common.Hash{}) {
				root.AuthenticationEvidence, err = proof.EncodeABI()
				if err != nil {
					return nil, err
				}
			}
			opened[p.Identity] = root
		}
		segments = append(segments, bridge.Segment{Root: root, Range: part})
	}
	return encodeSegments(segments, options)
}

func encodeSegments(segments []bridge.Segment, options ExecutionOptions) ([]byte, error) {
	batch, err := bridge.BuildBatch(segments)
	if err != nil {
		return nil, err
	}
	if options.Cancel {
		if len(batch.Ranges) != 1 {
			return nil, errors.New("expected one cancellation")
		}
		return batch.Ranges[0].Cancellation()
	}
	batch.GasFloor, batch.RequireAll = options.GasFloor, options.RequireAll
	return batch.Calldata()
}
