package imt

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
)

const TileFormatV1 protocol.TileFormatVersion = 1

var treeTag = crypto.Keccak256Hash([]byte("METIS_TREE_ID_V1"))

func TreeID(r bridge.RootIdentity) common.Hash {
	var fields [3]common.Hash
	binary.BigEndian.PutUint32(fields[0][28:], uint32(r.BridgeVersion))
	binary.BigEndian.PutUint64(fields[1][24:], r.EpochCapacity)
	fields[2][31] = Depth
	return crypto.Keccak256Hash(treeTag[:], r.SourceDomain[:], r.OutboxInstanceId[:], fields[0][:], fields[1][:], fields[2][:])
}

// RootRefBytes encodes the immutable reference shared by publishers and clients.
func RootRefBytes(root common.Hash, version protocol.TileFormatVersion, evidence common.Hash) []byte {
	raw := make([]byte, 3*common.HashLength)
	copy(raw, root[:])
	binary.BigEndian.PutUint32(raw[60:64], uint32(version))
	copy(raw[64:], evidence[:])
	return raw
}
