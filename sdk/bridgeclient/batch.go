package bridgeclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol/bridge"
)

// PrepareBatch builds one executeMessages call for independently verified
// ranges, including across Epochs. Preserve caller order and open each root
// once under the same canonical Ethereum block.
func (v *ExecutionView) PrepareBatch(ctx context.Context, client *http.Client, origin *url.URL, ranges []Proof) (Transaction, error) {
	data, err := batchCalldata(ranges, func(p Proof) (bridge.RootProof, error) {
		return v.opening(ctx, client, origin, p)
	})
	if err != nil {
		return Transaction{}, err
	}
	return v.transaction(ctx, data)
}

func batchCalldata(ranges []Proof, open func(Proof) (bridge.RootProof, error)) ([]byte, error) {
	if len(ranges) == 0 || len(ranges) > bridge.MaxBatchRanges {
		return nil, errors.New("invalid execution batch range count")
	}
	var segments []bridge.Segment
	opened := make(map[bridge.RootIdentity]bridge.RootInput)
	for _, p := range ranges {
		part := bridge.MessageRange{StartNonce: p.StartNonce}
		for _, raw := range p.Envelopes {
			part.Envelopes = append(part.Envelopes, raw)
		}
		for _, h := range p.Aux {
			part.AuxiliaryHashes = append(part.AuxiliaryHashes, h)
		}
		root, ok := opened[p.Identity]
		if !ok {
			proof, err := open(p)
			if err != nil {
				return nil, err
			}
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
