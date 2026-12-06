package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

const MLDSA65Algorithm uint16 = 1

type KeyRecord struct {
	Algorithm uint16
	PublicKey []byte `ssz-max:"8192"`
}

func (k KeyRecord) Clone() KeyRecord {
	k.PublicKey = bytes.Clone(k.PublicKey)
	return k
}

func (k KeyRecord) Equal(other KeyRecord) bool {
	return k.Algorithm == other.Algorithm && bytes.Equal(k.PublicKey, other.PublicKey)
}

func (k KeyRecord) ID(network NetworkInstanceID) Hash {
	return ConsensusKeyID(network, k.Algorithm, k.PublicKey)
}

func ConsensusKeyID(network NetworkInstanceID, algorithm uint16, canonicalKey []byte) Hash {
	b := append([]byte{}, network[:]...)
	b = binary.LittleEndian.AppendUint16(b, algorithm)
	return Hash(domainID("METIS_KEY_ID", append(b, canonicalKey...)))
}

// Index zero denotes the initial validator. Other indices register sequencers.
func GenesisProofDigest(network NetworkInstanceID, index uint64, owner, beneficiary common.Address, key KeyRecord) common.Hash {
	id := key.ID(network)
	b := append([]byte{}, network[:]...)
	b = binary.LittleEndian.AppendUint64(b, index)
	b = append(b, owner[:]...)
	b = append(b, beneficiary[:]...)
	return domainID("METIS_GENESIS_ROLE_POP", append(b, id[:]...))
}

const (
	MaxKeyRevealsPerCandidate = 16
	MaxKeyPublicBytes         = 8192
	MaxKeyProofBytes          = 65536
	// SSZ sequence, algorithm and two offsets.
	keyRevealFixedBytes = 8 + 2 + 4 + 4
	MaxKeyRevealBytes   = keyRevealFixedBytes + MaxKeyPublicBytes + MaxKeyProofBytes
)

// KeyReveal authenticates a pending KeyID. Its byte lists are canonical
// algorithm-specific encodings, subject to the common envelope limits.
type KeyReveal struct {
	Sequence  uint64
	Algorithm uint16
	PublicKey []byte `ssz-max:"8192"`
	Proof     []byte `ssz-max:"65536"`
}

func (r HubRequest) ProofDigest(hub common.Address) common.Hash {
	// The network, Hub and immutable sequence uniquely identify the authorized request.
	data := append([]byte{}, r.Instance[:]...)
	data = append(data, hub[:]...)
	data = binary.LittleEndian.AppendUint64(data, r.Sequence)
	return domainID("METIS_OPERATOR_POP", append(data, r.KeyID[:]...))
}

func (v *KeyReveal) AuthenticatedKey(r HubRequest, hub common.Address, policy SignaturePolicy) (KeyRecord, error) {
	if v.Sequence != r.Sequence {
		return KeyRecord{}, errors.New("key reveal sequence mismatch")
	}
	if ConsensusKeyID(NetworkInstanceID(r.Instance), v.Algorithm, v.PublicKey) != r.KeyID {
		return KeyRecord{}, errors.New("key reveal differs from pending KeyID")
	}
	key := KeyRecord{Algorithm: v.Algorithm, PublicKey: bytes.Clone(v.PublicKey)}
	d := r.ProofDigest(hub)
	if err := policy.VerifyDigest(SignDigest(d), v.Proof, key); err != nil {
		return KeyRecord{}, err
	}
	return key, nil
}
