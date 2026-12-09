// Package da implements the Metis Replay DA encoding.
package da

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"
	"slices"

	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/protocol"
)

const payloadPerElement = params.BlobTxBytesPerFieldElement - 1
const BlobCapacity = params.BlobTxFieldElementsPerBlob * payloadPerElement

// Pack splits a nonempty encoded BatchStream across consecutive blob positions.
func Pack(stream []byte) ([]kzg4844.Blob, error) {
	if len(stream) == 0 {
		return nil, errors.New("empty batch stream")
	}
	blobs := make([]kzg4844.Blob, 1+(len(stream)-1)/BlobCapacity)
	for i := range blobs {
		for offset := 0; offset < len(blobs[i]) && len(stream) > 0; offset += params.BlobTxBytesPerFieldElement {
			n := copy(blobs[i][offset+1:offset+params.BlobTxBytesPerFieldElement], stream)
			stream = stream[n:]
		}
	}
	return blobs, nil
}

// Unpack enforces the Manifest encoded length and canonical zero padding.
func Unpack(blobs []kzg4844.Blob, length int) ([]byte, error) {
	if length <= 0 || len(blobs) != 1+(length-1)/BlobCapacity {
		return nil, errors.New("blob count does not match encoded length")
	}
	stream := make([]byte, 0, length)
	for i := range blobs {
		for elem := range slices.Chunk(blobs[i][:], params.BlobTxBytesPerFieldElement) {
			n := min(payloadPerElement, length-len(stream))
			if elem[0] != 0 || len(bytes.Trim(elem[1+n:], "\x00")) != 0 {
				return nil, errors.New("invalid packed blob element or padding")
			}
			stream = append(stream, elem[1:1+n]...)
		}
	}
	return stream, nil
}

type Position struct {
	Network           protocol.NetworkInstanceID
	Settlement, Batch common.Hash
	Index             uint32
}

var bindingDomain = crypto.Keccak256Hash([]byte("METIS_KZG_BINDING_V1"))

// Challenge derives the evaluation point from the complete evaluation-form blob.
func (p Position) Challenge(blob *kzg4844.Blob, versionedHash common.Hash) kzg4844.Point {
	digest := crypto.Keccak256Hash(blob[:])
	index := binary.BigEndian.AppendUint32(nil, p.Index)
	hash := func(counter byte) []byte {
		return crypto.Keccak256(bindingDomain[:], p.Network[:], p.Settlement[:], p.Batch[:], index, versionedHash[:], digest[:], []byte{counter})
	}
	wide := new(big.Int).SetBytes(append(hash(0), hash(1)...))
	var point kzg4844.Point
	wide.Mod(wide, fr.Modulus()).FillBytes(point[:])
	return point
}

// Opening computes the host opening at the protocol-derived point.
func (p Position) Opening(blob *kzg4844.Blob) (commitment kzg4844.Commitment, proof kzg4844.Proof, claim kzg4844.Claim, err error) {
	commitment, err = kzg4844.BlobToCommitment(blob)
	if err != nil {
		return
	}
	point := p.Challenge(blob, kzg4844.CalcBlobHashV1(sha256.New(), &commitment))
	proof, claim, err = kzg4844.ComputeProof(blob, point)
	return
}

// PackedOpeningBytes is the calldata width of one point evaluation opening.
const PackedOpeningBytes = 160

// PackOpening writes the ordered coordinates and compressed KZG points for L1.
func PackOpening(z, y common.Hash, commitment kzg4844.Commitment, proof kzg4844.Proof) [PackedOpeningBytes]byte {
	var raw [PackedOpeningBytes]byte
	copy(raw[:32], z[:])
	copy(raw[32:64], y[:])
	copy(raw[64:112], commitment[:])
	copy(raw[112:], proof[:])
	return raw
}
