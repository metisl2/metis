package scheduler

import (
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol/bridge"
)

// DecodeBatch binds each segment to an independently approved source and root,
// then rejects reused source positions across ranges, including historical roots.
func DecodeBatch(method abi.Method, sources []bridge.SourceDomain, dispatcher common.Address, call Prepared) ([]bridge.Message, error) {
	if call.To != dispatcher || call.Value.ToInt().Sign() != 0 {
		return nil, errors.New("invalid batch destination or value")
	}
	batch, err := bridge.BatchInputs(method, call.Data)
	if err != nil {
		return nil, err
	}
	if err := batch.CheckPositions(); err != nil {
		return nil, err
	}
	domains, err := sourceDomains(sources)
	if err != nil {
		return nil, err
	}
	var messages []bridge.Message
	for _, part := range batch.Ranges {
		root := batch.Roots[part.RootIndex].Identity
		domain, ok := domains[root.SourceDomain]
		if !ok {
			return nil, errors.New("batch uses an unapproved source")
		}
		segment, err := decodeRange(root, domain, part.Envelopes, part.AuxiliaryHashes)
		if err != nil {
			return nil, err
		}
		if segment[0].SourceNonce != part.StartNonce {
			return nil, errors.New("range start differs from first envelope")
		}
		messages = append(messages, segment...)
	}
	return messages, nil
}
func sourceDomains(sources []bridge.SourceDomain) (map[common.Hash]bridge.SourceDomain, error) {
	domains := make(map[common.Hash]bridge.SourceDomain)
	for _, d := range sources {
		id, err := d.Hash()
		if err != nil {
			return nil, err
		}
		domains[id] = d
	}
	return domains, nil
}
