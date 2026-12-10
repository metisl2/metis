package storage

import (
	"bytes"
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
	return readPublicKey(s.db, s.network, algorithm, id)
}

func readPublicKey(db ethdb.KeyValueReader, network protocol.NetworkInstanceID, algorithm uint16, id protocol.Hash) ([]byte, error) {
	raw, err := readOptional(db, publicKeyKey(network, id))
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, ErrPublicKeyUnavailable
	}
	if err := protocol.ValidatePublicKeyPreimage(network, algorithm, id, raw); err != nil {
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
	if err := s.db.Put(publicKeyKey(s.network, id), raw); err != nil {
		return fmt.Errorf("store public key: %w", err)
	}
	return s.db.SyncKeyValue()
}

func publicKeyKey(network protocol.NetworkInstanceID, id protocol.Hash) []byte {
	return append(append([]byte("public-key/"), network[:]...), id[:]...)
}

const keyRevealPoPPrefix = "key-reveal-pop/"

func keyRevealPoPKey(network protocol.NetworkInstanceID, ref protocol.KeyRevealCommitment) []byte {
	key := append([]byte(keyRevealPoPPrefix), network[:]...)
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
	raw, err := readOptional(db, keyRevealPoPKey(network, ref))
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

// ReleaseKeyRevealPoP removes only the last committed use of this exact opening.
func ReleaseKeyRevealPoP(db ethdb.KeyValueReader, rows ethdb.KeyValueWriter, network protocol.NetworkInstanceID, ref protocol.KeyRevealCommitment, height uint64) (uint64, error) {
	key := keyRevealPoPKey(network, ref)
	raw, err := readOptional(db, key)
	if err != nil || raw == nil {
		return 0, err
	}
	if len(raw) < 8 {
		return 0, errors.New("corrupt archived PoP")
	}
	if binary.LittleEndian.Uint64(raw) != height {
		return 0, nil
	}
	return uint64(len(raw)), rows.Delete(key)
}

func CompactKeyRevealPoPs(db ethdb.Compacter, network protocol.NetworkInstanceID) error {
	prefix := append([]byte(keyRevealPoPPrefix), network[:]...)
	end := bytes.Clone(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 255 {
			end[i]++
			return db.Compact(prefix, end[:i+1])
		}
	}
	return errors.New("invalid PoP prefix")
}
