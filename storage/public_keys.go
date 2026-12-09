package storage

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

var ErrPublicKeyUnavailable = protocol.ErrPublicKeyUnavailable

// PublicKeyStore keeps authenticated public-key preimages outside the CL state
// tree. A store is scoped to one NetworkInstanceID.
type PublicKeyStore struct {
	db      ethdb.KeyValueStore
	network protocol.NetworkInstanceID
}

func NewPublicKeyStore(db ethdb.KeyValueStore, network protocol.NetworkInstanceID) PublicKeyStore {
	return PublicKeyStore{db: db, network: network}
}

func (s PublicKeyStore) Get(algorithm uint16, id protocol.Hash) ([]byte, error) {
	key := s.key(id)
	found, err := s.db.Has(key)
	if err != nil {
		return nil, errors.Join(ErrPublicKeyUnavailable, err)
	}
	if !found {
		return nil, ErrPublicKeyUnavailable
	}
	raw, err := s.db.Get(key)
	if err != nil {
		return nil, errors.Join(ErrPublicKeyUnavailable, err)
	}
	if err := protocol.ValidatePublicKeyPreimage(s.network, algorithm, id, raw); err != nil {
		return nil, errors.Join(ErrPublicKeyUnavailable, err)
	}
	return raw, nil
}

func (s PublicKeyStore) Put(algorithm uint16, id protocol.Hash, raw []byte) error {
	if err := protocol.ValidatePublicKeyPreimage(s.network, algorithm, id, raw); err != nil {
		return err
	}
	// The input is already authenticated by its content address. A valid
	// replacement repairs an unreadable or corrupt copy at the same address.
	if err := s.db.Put(s.key(id), raw); err != nil {
		return fmt.Errorf("store public key: %w", err)
	}
	return s.db.SyncKeyValue()
}

func (s PublicKeyStore) key(id protocol.Hash) []byte {
	return append(append([]byte("public-key/"), s.network[:]...), id[:]...)
}

func keyRevealPoPKey(network protocol.NetworkInstanceID, ref protocol.KeyRevealCommitment) []byte {
	key := append([]byte("key-reveal-pop/"), network[:]...)
	key = binary.LittleEndian.AppendUint64(key, ref.Sequence)
	key = binary.LittleEndian.AppendUint16(key, ref.Algorithm)
	key = append(key, ref.KeyID[:]...)
	return append(key, ref.PoPCommitment[:]...)
}

func ArchiveKeyRevealPoP(rows ethdb.KeyValueWriter, network protocol.NetworkInstanceID, ref protocol.KeyRevealCommitment, height uint64, proof []byte) error {
	return rows.Put(keyRevealPoPKey(network, ref), append(binary.LittleEndian.AppendUint64(nil, height), proof...))
}

func ReadArchivedKeyRevealPoP(db ethdb.KeyValueReader, network protocol.NetworkInstanceID, ref protocol.KeyRevealCommitment, head uint64) ([]byte, error) {
	const heightBytes = 8
	raw, err := db.Get(keyRevealPoPKey(network, ref))
	if err != nil {
		return nil, err
	}
	if len(raw) < heightBytes || len(raw) > heightBytes+protocol.MaxKeyProofBytes {
		return nil, protocol.ErrKeyRevealUnavailable
	}
	height := binary.LittleEndian.Uint64(raw[:heightBytes])
	if height == 0 || height > head {
		return nil, protocol.ErrKeyRevealUnavailable
	}
	proof := raw[heightBytes:]
	commitment, err := protocol.KeyRevealPoPCommitment(proof)
	if err != nil || commitment != ref.PoPCommitment {
		return nil, protocol.ErrKeyRevealUnavailable
	}
	return proof, nil
}
