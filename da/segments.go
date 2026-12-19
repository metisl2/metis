// Package da uses one bounded record stream per independent compression frame.
package da

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/klauspost/compress/zstd"

	"github.com/metisl2/metis/protocol"
)

const (
	codecNone                = 0
	codecZstd                = 1
	segmentRecordExtentBytes = 4
	// Applies independently to the encoded batch and to the expanded record
	// streams plus their outer extent.
	MaxBatchBytes = MaxBatchBlobs * BlobCapacity
	// One publication bitmap bit per position.
	MaxBatchBlobs   = 256
	MaxSegmentBytes = 16 << 20
)

type segmentEncoder struct {
	raw, compressed bytes.Buffer
	writer          *zstd.Encoder
	count           uint32
}

func (s *segmentEncoder) append(raw []byte, compress bool) error {
	if compress && s.writer == nil {
		w, err := zstd.NewWriter(&s.compressed, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithWindowSize(MaxSegmentBytes))
		if err != nil {
			return err
		}
		s.writer = w
	}
	start := s.raw.Len()
	s.raw.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(raw)))) // #nosec G115 -- canonical record bounded by MaxRecordBytes.
	s.raw.Write(raw)
	if s.writer != nil {
		if _, err := s.writer.Write(s.raw.Bytes()[start:]); err != nil {
			return err
		}
	}
	s.count++
	return nil
}

func (s *segmentEncoder) seal(stream []byte) ([]byte, error) {
	encoded, codec := s.raw.Bytes(), uint16(codecNone)
	if s.writer != nil {
		if err := s.writer.Close(); err != nil {
			return nil, err
		}
		if s.compressed.Len() < len(encoded) {
			encoded, codec = s.compressed.Bytes(), codecZstd
		}
	}
	stream = binary.LittleEndian.AppendUint16(stream, codec)
	stream = binary.LittleEndian.AppendUint32(stream, s.count)
	stream = binary.LittleEndian.AppendUint64(stream, uint64(s.raw.Len())) // #nosec G115 -- buffer length is nonnegative.
	stream = binary.LittleEndian.AppendUint64(stream, uint64(len(encoded)))
	return append(stream, encoded...), nil
}

// DecodeAll accepts concatenated frames. Segment framing permits exactly one.
// Walk only the block extents; the library authenticates checksum and decodes blocks.
func singleFrame(frame []byte) bool {
	var h zstd.Header
	if h.Decode(frame) != nil || h.Skippable || frame[4]&3 != 0 {
		return false
	}
	body := frame[h.HeaderSize:]
	for len(body) >= 3 {
		header := uint32(body[0]) | uint32(body[1])<<8 | uint32(body[2])<<16
		size := int(header >> 3)
		if (header>>1)&3 == 1 {
			size = 1
		}
		if size > len(body)-3 {
			return false
		}
		body = body[3+size:]
		if header&1 != 0 {
			if h.HasCheckSum {
				return len(body) == 4
			}
			return len(body) == 0
		}
	}
	return false
}

func visitSegments(stream []byte, remaining int, visit func([]byte) error) error {
	for len(stream) > 0 {
		if len(stream) < segmentHeaderSize {
			return errors.New("truncated segment header")
		}
		le := binary.LittleEndian
		codec, count := le.Uint16(stream), le.Uint32(stream[2:])
		rawLen, encLen := le.Uint64(stream[6:]), le.Uint64(stream[14:])
		stream = stream[segmentHeaderSize:]
		if count == 0 || rawLen == 0 || rawLen > MaxSegmentBytes || encLen == 0 || encLen > uint64(len(stream)) {
			return errors.New("segment exceeds extent or resource limit")
		}
		if int(rawLen) > remaining {
			return errors.New("batch expanded byte budget exceeded")
		}
		remaining -= int(rawLen)
		body, err := decodeBody(codec, stream[:encLen], rawLen)
		if err != nil {
			return err
		}
		stream = stream[encLen:]
		if err := visitSegmentRecords(body, count, visit); err != nil {
			return err
		}
	}
	return nil
}

func visitSegmentRecords(body []byte, count uint32, visit func([]byte) error) error {
	for range count {
		if len(body) < segmentRecordExtentBytes {
			return errors.New("missing record length")
		}
		n := binary.LittleEndian.Uint32(body)
		body = body[segmentRecordExtentBytes:]
		if n == 0 || n > protocol.MaxRecordBytes || uint64(n) > uint64(len(body)) {
			return errors.New("invalid record length")
		}
		if err := visit(body[:n:n]); err != nil {
			return err
		}
		body = body[n:]
	}
	if len(body) > 0 {
		return errors.New("trailing segment bytes")
	}
	return nil
}

func decodeBody(codec uint16, body []byte, rawLen uint64) ([]byte, error) {
	switch codec {
	case codecNone:
		if uint64(len(body)) != rawLen {
			return nil, errors.New("invalid NONE extent")
		}
	case codecZstd:
		if !singleFrame(body) {
			return nil, errors.New("expected exactly one Zstd frame without dictionary")
		}
		d, err := zstd.NewReader(nil, zstd.WithDecodeAllCapLimit(true), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(MaxSegmentBytes))
		if err != nil {
			return nil, err
		}
		body, err = d.DecodeAll(body, make([]byte, 0, rawLen))
		d.Close()
		if err != nil || uint64(len(body)) != rawLen {
			return nil, errors.New("invalid Zstd payload or expanded length")
		}
	default:
		return nil, errors.New("unsupported segment codec")
	}
	return body, nil
}
