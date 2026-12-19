// Package da implements the Metis Replay DA encoding.
package da

import (
	"bytes"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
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
