package genesis

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/holiman/uint256"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// AnchorSSZBytes is the fixed SSZ size of anchorValue, including its nested Origin.
const AnchorSSZBytes = 252

// PublishedOpening is private Batch input. Only the first record's authenticated
// parent determines the Published root used to delimit the carrier.
type PublishedOpening struct {
	ParentPublishedAnchorRoot common.Hash
	Proof                     hexutil.Bytes
}

func (o PublishedOpening) Verify(network, consensusRoot common.Hash) error {
	if o.ParentPublishedAnchorRoot == (common.Hash{}) {
		return errors.New("missing parent Published root")
	}
	return state.VerifyTypedProof(protocol.NetworkInstanceID(network), state.ConsensusStateRoot(consensusRoot), sourceAnchor, nil, protocol.Hash(o.ParentPublishedAnchorRoot), o.Proof)
}

// PublishedPath is the V1 Published leaf at namespace 9 with an empty key.
func PublishedPath(network common.Hash) protocol.Hash {
	return state.TypedPath(protocol.NetworkInstanceID(network), sourceAnchor, nil)
}

// PublishedProof can also be used with a Frontier that actually opened the
// Published leaf. A missing path or wrong value fails the root check.
func PublishedProof(tree *state.Tree, network, published common.Hash) (PublishedOpening, error) {
	path := PublishedPath(network)
	o := PublishedOpening{published, tree.SiblingProof(path)}
	if err := o.Verify(network, common.Hash(tree.Root())); err != nil {
		return PublishedOpening{}, err
	}
	return o, nil
}

// PublishedAnchor opens the committed fields only. It creates neither a
// native observation nor a history proof. The caller authenticates expected.
func (i *Image) PublishedAnchor(raw []byte, expected common.Hash) (l1source.Anchor, error) {
	if len(raw) != AnchorSSZBytes {
		return l1source.Anchor{}, errors.New("invalid Anchor SSZ length")
	}
	a, err := OpenPublishedAnchor(raw, expected)
	if err != nil {
		return l1source.Anchor{}, err
	}
	if a.Origin.EthereumNetworkIdentity != i.authority.Genesis {
		return l1source.Anchor{}, errors.New("anchor from another Ethereum network")
	}
	if err = i.authority.CheckAnchorSlot(a.Origin.Timestamp, a.BeaconSlot, a.ForkVersion); err != nil {
		return l1source.Anchor{}, err
	}
	var base, blob uint256.Int
	if err = base.UnmarshalSSZ(a.BaseFee[:]); err != nil {
		return l1source.Anchor{}, err
	}
	if err = blob.UnmarshalSSZ(a.BlobFee[:]); err != nil {
		return l1source.Anchor{}, err
	}
	return l1source.Anchor{
		AuthenticationVersion: a.Origin.AuthenticationVersion, Finality: a.BeaconRoot,
		BeaconSlot: a.BeaconSlot, ForkVersion: a.ForkVersion, Execution: a.Origin.BlockHash,
		State: a.Origin.StateRoot, Number: a.Origin.BlockNumber, Time: a.Origin.Timestamp,
		BaseFee: base.ToBig(), BlobFee: blob.ToBig(),
	}, nil
}
