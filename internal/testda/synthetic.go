package testda

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// SyntheticOpening supplies an actual Published leaf for tests that construct
// their own headers instead of using installed history.
func SyntheticOpening(network, published common.Hash) (common.Hash, genesis.PublishedOpening, error) {
	s := &state.BidState{Tree: *state.New(protocol.NetworkInstanceID(network))}
	if err := new(genesis.Image).PublishAnchor(s, published); err != nil {
		return common.Hash{}, genesis.PublishedOpening{}, err
	}
	opening, err := genesis.PublishedProof(&s.Tree, network, published)
	return common.Hash(s.Tree.Root()), opening, err
}
