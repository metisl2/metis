package storage

import (
	"encoding/binary"
	"errors"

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

func LatestAuthorization(db ethdb.Iteratee, height uint64, schedule protocol.Schedule) (*protocol.DeliveryAuthorization, error) {
	iter := db.NewIterator(authorizationPrefix(height), nil)
	defer iter.Release()
	if !iter.Next() {
		return nil, iter.Error()
	}
	var auth protocol.DeliveryAuthorization
	if err := protocol.UnmarshalSSZ(&auth, iter.Value()); err != nil {
		return nil, err
	}
	if err := schedule.CheckOpen(&auth.Open.Open); err != nil {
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

// RememberAuthorization checks the closest signed windows on either side of a
// new round. For an existing round it compares the first authenticated object.
func RememberAuthorization(db ethdb.KeyValueStore, height uint64, current *protocol.DeliveryAuthorization, compare func(*protocol.DeliveryAuthorization, *protocol.DeliveryAuthorization) error) (uint64, error) {
	round := current.Recovery.RecoveryRound
	prefix := authorizationPrefix(height)
	it := db.NewIterator(prefix, nil)
	defer it.Release()
	var highest, later uint64
	for it.Next() {
		suffix := it.Key()[len(prefix):]
		if len(suffix) != 8 {
			return highest, errors.New("invalid delivery authorization key")
		}
		known := ^binary.BigEndian.Uint64(suffix)
		highest = max(highest, known)
		if known > round {
			later = known
			continue
		}
		var auth protocol.DeliveryAuthorization
		if err := protocol.UnmarshalSSZ(&auth, it.Value()); err != nil {
			return highest, err
		}
		if err := compare(&auth, current); err != nil {
			return highest, err
		}
		if known == round {
			return highest, db.SyncKeyValue()
		}
		break
	}
	if err := it.Error(); err != nil {
		return highest, err
	}
	if later != 0 {
		auth, err := ReadAuthorization(db, height, later)
		if err != nil {
			return highest, err
		}
		if err := compare(auth, current); err != nil {
			return highest, err
		}
	}
	return highest, StoreAuthorization(db, height, current)
}

func StoreAuthorization(db ethdb.KeyValueStore, height uint64, auth *protocol.DeliveryAuthorization) error {
	raw, err := protocol.MarshalSSZ(auth)
	if err != nil {
		return err
	}
	return putSynced(db, authorizationKey(height, auth.Recovery.RecoveryRound), raw)
}
