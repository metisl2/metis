package bridgeclient

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol/bridge"
)

func batchCalldata(ranges []selection) ([]byte, error) {
	if len(ranges) == 0 || len(ranges) > bridge.MaxBatchRanges {
		return nil, errors.New("invalid execution batch range count")
	}
	var segments []bridge.Segment
	opened := make(map[bridge.RootIdentity]bridge.RootInput)
	for _, p := range ranges {
		part := bridge.MessageRange{StartNonce: p.StartNonce, Envelopes: bridge.ABIByteSlices(p.Envelopes)}
		for _, h := range p.Aux {
			part.AuxiliaryHashes = append(part.AuxiliaryHashes, h)
		}
		root, ok := opened[p.Identity]
		if !ok {
			proof := p.opening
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
	return bridge.EncodeBatch(segments)
}
