package imt

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
)

const TileFormatV1 protocol.TileFormatVersion = 1
const RootRefSize = 6 * common.HashLength

var treeTag = crypto.Keccak256Hash([]byte("METIS_TREE_ID_V1"))

func TreeID(r bridge.RootIdentity) common.Hash {
	var k common.Hash
	binary.BigEndian.PutUint64(k[24:], r.EpochCapacity)
	return crypto.Keccak256Hash(treeTag[:], r.SourceDomain[:], k[:])
}

func RootRefBytes(r bridge.RootIdentity, version protocol.TileFormatVersion, evidence common.Hash) []byte {
	raw := make([]byte, RootRefSize)
	copy(raw, r.SourceDomain[:])
	binary.BigEndian.PutUint64(raw[56:64], r.EpochCapacity)
	binary.BigEndian.PutUint64(raw[88:96], r.RootGlobalCount)
	copy(raw[96:], r.Root[:])
	binary.BigEndian.PutUint32(raw[156:160], uint32(version))
	copy(raw[160:], evidence[:])
	return raw
}

// ReadRootRef checks ABI padding before deriving the local epoch fields.
func ReadRootRef(raw []byte, d bridge.SourceDomain) (bridge.RootIdentity, common.Hash, error) {
	var r bridge.RootIdentity
	var evidence common.Hash
	if len(raw) != RootRefSize {
		return r, evidence, errors.New("invalid RootRef size")
	}
	k, n := binary.BigEndian.Uint64(raw[56:64]), binary.BigEndian.Uint64(raw[88:96])
	r, err := bridge.NewRootIdentity(d, k, n, common.Hash(raw[96:128]))
	if err != nil {
		return r, evidence, err
	}

	evidence = common.Hash(raw[160:])
	if string(raw) != string(RootRefBytes(r, TileFormatV1, evidence)) {
		return r, evidence, errors.New("invalid RootRef encoding or tile version")
	}
	return r, evidence, nil
}
