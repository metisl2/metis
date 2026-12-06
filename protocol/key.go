package protocol

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

const MLDSA65Algorithm uint16 = 1

type KeyRecord struct {
	Algorithm uint16
	PublicKey NativePublicKey
}

func (k NativePublicKey) Record() KeyRecord { return KeyRecord{MLDSA65Algorithm, k} }
func (k NativePublicKey) ID(network NetworkInstanceID) Hash {
	return ConsensusKeyID(network, MLDSA65Algorithm, k[:])
}

func ConsensusKeyID(network NetworkInstanceID, algorithm uint16, canonicalKey []byte) Hash {
	b := append([]byte{}, network[:]...)
	b = binary.LittleEndian.AppendUint16(b, algorithm)
	return Hash(domainID("METIS_KEY_ID", append(b, canonicalKey...)))
}

// Index zero denotes the initial validator. Other indices register sequencers.
func GenesisProofDigest(network NetworkInstanceID, index uint64, owner, beneficiary common.Address, key NativePublicKey) common.Hash {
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

func (v *KeyReveal) AuthenticatedKey(r HubRequest, hub common.Address) (NativePublicKey, error) {
	if v.Sequence != r.Sequence {
		return NativePublicKey{}, errors.New("key reveal sequence mismatch")
	}
	if ConsensusKeyID(NetworkInstanceID(r.Instance), v.Algorithm, v.PublicKey) != r.KeyID {
		return NativePublicKey{}, errors.New("key reveal differs from pending KeyID")
	}
	switch v.Algorithm {
	case MLDSA65Algorithm:
		if len(v.PublicKey) != len(NativePublicKey{}) || len(v.Proof) != len(NativeSignature{}) {
			return NativePublicKey{}, errors.New("incorrect ML-DSA-65 key or proof length")
		}
		d := r.ProofDigest(hub)
		if err := VerifyNativeDigest(d[:], v.Proof, v.PublicKey); err != nil {
			return NativePublicKey{}, err
		}
		return NativePublicKey(v.PublicKey), nil
	default:
		return NativePublicKey{}, errors.New("unsupported key reveal algorithm")
	}
}
