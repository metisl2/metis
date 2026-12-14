package protocol

import (
	"github.com/ethereum/go-ethereum/common"
)

type RolePeerRecord struct {
	Instance        common.Hash
	Role            uint8
	SequencerIndex  uint64
	KeyID           Hash
	Peer            []byte `ssz-max:"64"`
	Issued, Expires uint64
}
type SignedRoute struct {
	Record    RolePeerRecord
	Signature NativeSignature `ssz-max:"65536"`
}

// RecoveryRequest binds the old role to one signed Selection. Serving an installed
// result does not insert the expired role in the current relay ACL.
type RecoveryRequest struct {
	Height             uint64
	Auction, Selection common.Hash
	Route              SignedRoute
}

func (r *RolePeerRecord) SigningDigest() (common.Hash, error) {
	h, err := HashTreeRoot(r)
	if err != nil {
		return common.Hash{}, err
	}
	return domainID("METIS_ROLE_PEER_RECORD", h[:]), nil
}

const RouteLifetimeSeconds uint64 = 120

const (
	ValidatorRole uint8 = 1
	SequencerRole uint8 = 2
)

// RouteIdentity is also the 9-byte SSZ lookup key. A Validator has zero padding.
type RouteIdentity struct {
	Role           uint8
	SequencerIndex uint64
}

func ValidatorRoute() RouteIdentity { return RouteIdentity{Role: ValidatorRole} }
func SequencerRoute(index uint64) RouteIdentity {
	return RouteIdentity{Role: SequencerRole, SequencerIndex: index}
}
func (r RolePeerRecord) Identity() RouteIdentity { return RouteIdentity{r.Role, r.SequencerIndex} }
