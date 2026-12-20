// Package da implements the Metis Replay DA encoding.
package da

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
)

const (
	elementsPerGroup  = 4
	encodedGroupBytes = elementsPerGroup * params.BlobTxBytesPerFieldElement
	payloadPerGroup   = 127
	BlobCapacity      = params.BlobTxFieldElementsPerBlob / elementsPerGroup * payloadPerGroup
)

// Pack splits a nonempty BatchStream into consecutive Blobs. The Manifest
// carries the length, so the first group has the same layout as every other.
func Pack(stream []byte) ([]kzg4844.Blob, error) {
	if len(stream) == 0 || len(stream) > MaxBatchBytes {
		return nil, errors.New("invalid batch stream length")
	}
	blobs := make([]kzg4844.Blob, 1+(len(stream)-1)/BlobCapacity)
	for i := range blobs {
		raw := blobs[i][:]
		for len(raw) > 0 && len(stream) > 0 {
			dst := (*[encodedGroupBytes]byte)(raw)
			if len(stream) < payloadPerGroup {
				var last [payloadPerGroup]byte
				copy(last[:], stream)
				packGroup(dst, &last)
				return blobs, nil
			}
			packGroup(dst, (*[payloadPerGroup]byte)(stream))
			raw = raw[encodedGroupBytes:]
			stream = stream[payloadPerGroup:]
		}
	}
	return blobs, nil
}

// In OP's group layout the four 31-byte tails carry verbatim data. The
// three intervening bytes supply the low six bits of each field prefix.
func packGroup(dst *[encodedGroupBytes]byte, src *[payloadPerGroup]byte) {
	x, y, z := src[31], src[63], src[95]
	dst[0] = x & 0x3f
	dst[32] = (x&0xc0)>>2 | y&0x0f
	dst[64] = z & 0x3f
	dst[96] = (z&0xc0)>>2 | y>>4
	copy(dst[1:32], src[:31])
	copy(dst[33:64], src[32:63])
	copy(dst[65:96], src[64:95])
	copy(dst[97:], src[96:])
}

func unpackGroup(dst *[payloadPerGroup]byte, src *[encodedGroupBytes]byte) error {
	a, b, c, d := src[0], src[32], src[64], src[96]
	if (a|b|c|d)&0xc0 != 0 {
		return errors.New("invalid blob element")
	}
	copy(dst[:31], src[1:32])
	dst[31] = a | (b&0x30)<<2
	copy(dst[32:63], src[33:64])
	dst[63] = b&0x0f | (d&0x0f)<<4
	copy(dst[64:95], src[65:96])
	dst[95] = c | (d&0x30)<<2
	copy(dst[96:], src[97:])
	return nil
}

// Unpack validates padding in logical byte order, including the bits
// carried by field prefixes in the last partial group.
func Unpack(blobs []kzg4844.Blob, length int) ([]byte, error) {
	if length <= 0 || length > MaxBatchBytes || len(blobs) != 1+(length-1)/BlobCapacity {
		return nil, errors.New("blob count does not match encoded length")
	}
	stream := make([]byte, (1+(length-1)/payloadPerGroup)*payloadPerGroup)
	dst := stream
	for i := range blobs {
		raw := blobs[i][:]
		for len(raw) > 0 && len(dst) > 0 {
			if err := unpackGroup((*[payloadPerGroup]byte)(dst), (*[encodedGroupBytes]byte)(raw)); err != nil {
				return nil, err
			}
			raw = raw[encodedGroupBytes:]
			dst = dst[payloadPerGroup:]
		}
		// An unused group has exactly one valid encoding, all zeros.
		if len(bytes.Trim(raw, "\x00")) != 0 {
			return nil, errors.New("nonzero blob padding")
		}
	}
	if len(bytes.Trim(stream[length:], "\x00")) != 0 {
		return nil, errors.New("nonzero blob padding")
	}
	return stream[:length], nil
}
