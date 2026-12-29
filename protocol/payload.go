package protocol

import (
	"encoding/binary"
	"slices"

	"github.com/ethereum/go-ethereum/crypto"
)

// ObjectDescriptor binds original bytes before transport or DA encoding.
type ObjectDescriptor struct {
	ObjectType, CodecVersion uint16
	OriginalByteLength       uint64
	OriginalBytesHash        Hash
}

const CandidateObject uint16 = 1
const NativeSSZ uint16 = 1

func objectDomain(label string) (d Hash) { copy(d[:], label); return }

func DescribeObject(kind, version uint16, original []byte) ObjectDescriptor {
	d := objectDomain("METIS_OBJECT")
	return ObjectDescriptor{kind, version, uint64(len(original)), Hash(crypto.Keccak256Hash(d[:], original))}
}

func PayloadCommitment(auction Hash, candidate ObjectDescriptor, sidecars []ObjectDescriptor) Hash {
	domain := objectDomain("METIS_PAYLOAD_INPUT")
	b := append(slices.Clone(domain[:]), auction[:]...)
	appendDescriptor := func(d ObjectDescriptor) {
		b = binary.LittleEndian.AppendUint16(b, d.ObjectType)
		b = binary.LittleEndian.AppendUint16(b, d.CodecVersion)
		b = binary.LittleEndian.AppendUint64(b, d.OriginalByteLength)
		b = append(b, d.OriginalBytesHash[:]...)
	}
	appendDescriptor(candidate)
	b = binary.LittleEndian.AppendUint64(b, uint64(len(sidecars)))
	for _, d := range sidecars {
		appendDescriptor(d)
	}
	return Keccak256(b)
}

// MatchesCandidate authenticates the exact delivery before any layout scan.
func (d ObjectDescriptor) MatchesCandidate(raw []byte) bool {
	return uint64(len(raw)) == d.OriginalByteLength && DescribeObject(CandidateObject, NativeSSZ, raw) == d
}
