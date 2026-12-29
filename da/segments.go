// Package da uses one bounded record stream per independent compression frame.
package da

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/klauspost/compress/zstd"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

const (
	codecNone                = 0
	codecZstd                = 1
	segmentRecordExtentBytes = 4
	// Applies independently to encoded, compact and canonical streams.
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

func (s *segmentEncoder) append(raw, anchor []byte, compress bool) error {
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
	s.raw.Write(anchor)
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
func singleFrame(frame []byte, rawLen uint64) bool {
	var h zstd.Header
	if h.Decode(frame) != nil || h.Skippable || frame[4]&3 != 0 || h.HasFCS && h.FrameContentSize != rawLen {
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

func visitSegments(stream []byte, remaining int, visit func([]byte, uint32) error) error {
	for len(stream) > 0 {
		if len(stream) < segmentHeaderSize {
			return errors.New("truncated segment header")
		}
		le := binary.LittleEndian
		codec, count := le.Uint16(stream), le.Uint32(stream[2:])
		rawLen, encLen := le.Uint64(stream[6:]), le.Uint64(stream[14:])
		stream = stream[segmentHeaderSize:]
		if count == 0 || uint64(count) > rawLen/(segmentRecordExtentBytes+1) || rawLen > MaxSegmentBytes || encLen == 0 || encLen > uint64(len(stream)) {
			return errors.New("segment exceeds extent or resource limit")
		}
		if int(rawLen) > remaining {
			return errors.New("batch compact byte budget exceeded")
		}
		remaining -= int(rawLen)
		body, err := decodeBody(codec, stream[:encLen], rawLen)
		if err != nil {
			return err
		}
		stream = stream[encLen:]
		if err := visit(body, count); err != nil {
			return err
		}
	}
	return nil
}

// takeCompact returns exactly the length-prefixed record. Only its fixed
// fields and the entering Published root can delimit a following Anchor.
func takeCompact(body []byte) (raw, rest []byte, err error) {
	if len(body) < segmentRecordExtentBytes {
		return nil, nil, errors.New("missing record length")
	}
	n := binary.LittleEndian.Uint32(body)
	body = body[segmentRecordExtentBytes:]
	if n == 0 || n > protocol.MaxRecordBytes || uint64(n) > uint64(len(body)) {
		return nil, nil, errors.New("invalid record length")
	}
	return body[:n:n], body[n:], nil
}

type recordBounds struct {
	compact int
	prefix  int
	anchor  int
}

// Use a provisional P to delimit the entire Segment. No allocation or
// delivery of restored records occurs before budget validation.
func preflightSegment(body []byte, count uint32, remaining int, published common.Hash) ([]recordBounds, int, common.Hash, error) {
	var entries []recordBounds
	var previous protocol.CommitResult
	total := 0
	next := published
	rest := body
	for range count {
		raw, tail, err := takeCompact(rest)
		if err != nil {
			return nil, 0, published, err
		}
		prefix, n, err := compactExtent(raw, previous)
		if err != nil {
			return nil, 0, published, err
		}
		plan := common.Hash(raw[prefixBase(previous)-commonSuffix:])
		anchor := 0
		if plan != next {
			anchor = genesis.AnchorSSZBytes
			if len(tail) < anchor {
				return nil, 0, published, errors.New("missing UPDATE anchor")
			}
		}
		previous = protocol.CommitResult(raw[0] & tagKindMask)
		if previous == protocol.Normal {
			next = plan
		}
		rest = tail[anchor:]
		total += segmentRecordExtentBytes + n + anchor
		if total > MaxSegmentBytes {
			return nil, 0, published, errors.New("segment expanded byte budget exceeded")
		}
		if total > remaining {
			return nil, 0, published, errors.New("batch expanded byte budget exceeded")
		}
		entries = append(entries, recordBounds{len(raw), prefix, anchor})
	}
	if len(rest) != 0 {
		return nil, 0, published, errors.New("trailing segment bytes")
	}
	return entries, total, next, nil
}

func visitCompactSegments(stream []byte, budget int, published common.Hash, visit func(raw, anchor []byte, prefix int, first bool) error) error {
	remaining := budget
	return visitSegments(stream, budget, func(body []byte, count uint32) error {
		entries, total, next, err := preflightSegment(body, count, remaining, published)
		if err != nil {
			return err
		}
		remaining -= total
		for i, e := range entries {
			body = body[segmentRecordExtentBytes:]
			end := e.compact + e.anchor
			var anchor []byte
			if e.anchor != 0 {
				anchor = body[e.compact:end:end]
			}
			if err := visit(body[:e.compact:e.compact], anchor, e.prefix, i == 0); err != nil {
				return err
			}
			body = body[end:]
		}
		published = next
		return nil
	})
}

func decodeBody(codec uint16, body []byte, rawLen uint64) ([]byte, error) {
	switch codec {
	case codecNone:
		if uint64(len(body)) != rawLen {
			return nil, errors.New("invalid NONE extent")
		}
	case codecZstd:
		if !singleFrame(body, rawLen) {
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
