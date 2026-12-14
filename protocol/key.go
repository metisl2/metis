package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

const MLDSA65Algorithm uint16 = 1

// KeyRecord is the committed 34-byte role key. Public keys are resolved
// through the network-scoped content address when a signature is checked.
type KeyRecord struct {
	Algorithm uint16
	KeyID     Hash
}

type SigningKey struct {
	Algorithm uint16
	PublicKey []byte `ssz-max:"8192"`
}

func (k SigningKey) Clone() SigningKey {
	k.PublicKey = bytes.Clone(k.PublicKey)
	return k
}

func (k SigningKey) Equal(other SigningKey) bool {
	return k.Algorithm == other.Algorithm && bytes.Equal(k.PublicKey, other.PublicKey)
}

func (k SigningKey) ID(network NetworkInstanceID) Hash {
	return ConsensusKeyID(network, k.Algorithm, k.PublicKey)
}

func (k SigningKey) Record(network NetworkInstanceID) KeyRecord {
	return KeyRecord{Algorithm: k.Algorithm, KeyID: k.ID(network)}
}

// Resolve checks the preimage at the boundary, including when an offline
// witness supplies it directly instead of using the durable store.
func (k KeyRecord) Resolve(network NetworkInstanceID, get func(KeyRecord) ([]byte, error)) (SigningKey, error) {
	if get == nil {
		return SigningKey{}, ErrPublicKeyUnavailable
	}
	raw, err := get(k)
	if err != nil {
		return SigningKey{}, err
	}
	if err := ValidatePublicKeyPreimage(network, k.Algorithm, k.KeyID, raw); err != nil {
		return SigningKey{}, errors.Join(ErrPublicKeyUnavailable, err)
	}
	return SigningKey{Algorithm: k.Algorithm, PublicKey: raw}, nil
}

var ErrPublicKeyUnavailable = errors.New("public key unavailable")

func ConsensusKeyID(network NetworkInstanceID, algorithm uint16, canonicalKey []byte) Hash {
	b := append([]byte{}, network[:]...)
	b = binary.LittleEndian.AppendUint16(b, algorithm)
	return Hash(domainID("METIS_KEY_ID", append(b, canonicalKey...)))
}

// ValidatePublicKeyPreimage binds an algorithm-specific public key to an
// authenticated KeyID. Historical algorithm eligibility is checked separately.
func ValidatePublicKeyPreimage(network NetworkInstanceID, algorithm uint16, id Hash, raw []byte) error {
	if len(raw) > MaxKeyPublicBytes {
		return errors.New("public key exceeds envelope")
	}
	if _, err := parseNativePublicKey(algorithm, raw); err != nil {
		return err
	}
	if id == (Hash{}) || ConsensusKeyID(network, algorithm, raw) != id {
		return errors.New("public key differs from KeyID")
	}
	return nil
}

// The Validator has no index or Owner in the shared role preimage.
func ValidatorGenesisProofDigest(network NetworkInstanceID, beneficiary common.Address, key SigningKey) common.Hash {
	return genesisProofDigest(network, ValidatorRole, 0, common.Address{}, beneficiary, key)
}
func SequencerGenesisProofDigest(network NetworkInstanceID, index uint64, owner, beneficiary common.Address, key SigningKey) common.Hash {
	return genesisProofDigest(network, SequencerRole, index, owner, beneficiary, key)
}
func genesisProofDigest(network NetworkInstanceID, role byte, index uint64, owner, beneficiary common.Address, key SigningKey) common.Hash {
	id := key.ID(network)
	b := append([]byte{}, network[:]...)
	b = append(b, role)
	b = binary.LittleEndian.AppendUint64(b, index)
	b = append(b, owner[:]...)
	b = append(b, beneficiary[:]...)
	return domainID("METIS_GENESIS_ROLE_POP", append(b, id[:]...))
}

const (
	MaxKeyRevealsPerCandidate = 16
	MaxKeyPublicBytes         = 8192
	MaxKeyProofBytes          = 65536
)

func (r HubRequest) ProofDigest(hub common.Address) common.Hash {
	// The network, Hub and immutable sequence uniquely identify the authorized request.
	data := append([]byte{}, r.Instance[:]...)
	data = append(data, hub[:]...)
	data = binary.LittleEndian.AppendUint64(data, r.Sequence)
	return domainID("METIS_OPERATOR_POP", append(data, r.KeyID[:]...))
}
