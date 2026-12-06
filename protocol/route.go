package protocol

import (
	"github.com/ethereum/go-ethereum/common"
)

type RolePeerRecord struct {
	Instance         common.Hash
	Role             uint8
	Index            uint64
	Operator         NativePublicKey
	SignatureProfile uint16
	Peer             []byte `ssz-max:"64"`
	Issued, Expires  uint64
}
type SignedRoute struct {
	Record    RolePeerRecord
	Signature NativeSignature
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

func RouteRole(index uint64) uint8 {
	if index == 0 {
		return 1
	}
	return 2
}
