package bridgeclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/executor/scheduler"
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
	if len(ranges) == 0 || len(ranges) > scheduler.MaxBatchRanges {
		return nil, errors.New("invalid execution batch range count")
	}
	var batch scheduler.ExecutionBatch
	indices := make(map[bridge.RootIdentity]uint32)
	type position struct {
		domain common.Hash
		nonce  uint64
	}
	seen := make(map[position]bool)
	for _, p := range ranges {
		if len(p.Envelopes) == 0 || len(p.Envelopes) > scheduler.MaxBatchMessages-len(seen) {
			return nil, errors.New("invalid execution batch message count")
		}
		part := scheduler.MessageRange{StartNonce: p.StartNonce}
		for i, raw := range p.Envelopes {
			key := position{p.Identity.SourceDomain, p.StartNonce + uint64(i)}
			if seen[key] {
				return nil, errors.New("overlapping source positions")
			}
			seen[key] = true
			part.Envelopes = append(part.Envelopes, raw)
		}
		for _, h := range p.Aux {
			part.AuxiliaryHashes = append(part.AuxiliaryHashes, h)
		}
		index, ok := indices[p.Identity]
		if !ok {
			proof, err := open(p)
			if err != nil {
				return nil, err
			}
			root := scheduler.RootInput{Identity: p.Identity}
			if proof.AcceptedID != (common.Hash{}) {
				root.AuthenticationEvidence, err = proof.EncodeABI()
				if err != nil {
					return nil, err
				}
			}
			index = uint32(len(batch.Roots)) // #nosec G115 -- bounded by MaxBatchRanges
			indices[p.Identity] = index
			batch.Roots = append(batch.Roots, root)
		}
		part.RootIndex = index
		batch.Ranges = append(batch.Ranges, part)
	}
	method := bridge.ExecuteMessagesMethod()
	args, err := method.Inputs.Pack(batch)
	if err != nil {
		return nil, err
	}
	return append(method.ID, args...), nil
}
