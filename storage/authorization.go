package storage

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

const authorizationNamespace = "delivery-authorization/"

func authorizationPrefix(height uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(authorizationNamespace), height)
}

func authorizationKey(height, round uint64) []byte {
	// Descending round keys put the latest authorization first.
	return binary.BigEndian.AppendUint64(authorizationPrefix(height), ^round)
}

func LatestAuthorization(db ethdb.Iteratee, height uint64) (*protocol.DeliveryAuthorization, error) {
	iter := db.NewIterator(authorizationPrefix(height), nil)
	defer iter.Release()
	if !iter.Next() {
		return nil, iter.Error()
	}
	var auth protocol.DeliveryAuthorization
	if err := protocol.UnmarshalSSZ(&auth, iter.Value()); err != nil {
		return nil, err
	}
	return &auth, nil
}

func ReadAuthorization(db ethdb.KeyValueReader, height, round uint64) (*protocol.DeliveryAuthorization, error) {
	raw, err := readOptional(db, authorizationKey(height, round))
	if err != nil || raw == nil {
		return nil, err
	}
	var auth protocol.DeliveryAuthorization
	return &auth, protocol.UnmarshalSSZ(&auth, raw)
}

func StoreAuthorization(db ethdb.KeyValueStore, height uint64, auth *protocol.DeliveryAuthorization) error {
	raw, err := protocol.MarshalSSZ(auth)
	if err != nil {
		return err
	}
	return putSynced(db, authorizationKey(height, auth.Recovery.DecisionRecoveryRound), raw)
}
