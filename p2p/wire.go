// Package p2p implements the development profile's bounded Metis streams.
package p2p

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/klauspost/compress/zstd"
	"github.com/libp2p/go-libp2p/core/network"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

const (
	controlLimit       = 64 << 10
	historyLimit       = 32 << 20
	frameHeader        = 10 // SSZ kind:u8, codec:u8, original_length:u32, payload offset:u32
	requestFrame  byte = 1
	responseFrame byte = 2
	terminalFrame byte = 3
)

const methodV1 = "1.0.0"

type method struct {
	name, version                     string
	requestLimit, responseLimit       uint32
	compressRequest, compressResponse bool
}

func (m method) inboundTimeout() time.Duration {
	switch m {
	case status:
		return statusRefreshTimeout
	case headUpdate:
		return headUpdateSendTimeout
	default:
		return 10 * time.Second
	}
}

// Two publication offsets plus the bounded route and signed replay inputs.
const replayPublicationLimit = 8 + signedRouteSSZLimit + signedReplayLimit

// SignedRoute offsets, RolePeerRecord fixed fields and Peer bytes, and signature.
const signedRouteSSZLimit = 8 + (32 + 1 + 8 + 32 + 4 + 8 + 8 + 64) + 65536

var (
	register    = method{"routing/register", methodV1, controlLimit, controlLimit, false, false}
	lookup      = method{"routing/lookup", methodV1, controlLimit, controlLimit, false, false}
	status      = method{"status", methodV1, statusBytes, statusBytes, false, false}
	headUpdate  = method{"head-update", methodV1, headBytes, 0, false, false}
	Open        = method{"auction/open", methodV1, controlLimit, controlLimit, false, false}
	BidUpdate   = method{"auction/bid-update", methodV1, 8 + signedRouteSSZLimit + controlLimit, 1, false, false}
	l1Witness   = method{"auction/l1-witness", methodV1, controlLimit, storage.ReplaySourceLimit, false, true}
	History     = method{"history/manifest", methodV1, controlLimit, controlLimit, false, false}
	WitnessPage = method{"history/witness-page", methodV1, controlLimit, controlLimit, false, false}
	Chunk       = method{"history/chunk", methodV1, controlLimit, chunkBytes, false, true}
	Publish     = method{"history/publish", methodV1, replayPublicationLimit, controlLimit, false, false}
	Recover     = method{"recovery/decision", methodV1, controlLimit, protocol.MaxRecordBytes, false, true}
)

var SignedReplayManifest = method{"history/signed-replay", methodV1, controlLimit, controlLimit, false, false}

func writeFrame(w io.Writer, kind byte, raw []byte, maximum uint32, compress bool) error {
	if uint64(len(raw)) > uint64(maximum) {
		return errors.New("frame exceeds service limit")
	}
	payload := raw
	var codec byte
	if compress && len(raw) >= 1024 {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return err
		}
		compressed := enc.EncodeAll(raw, nil)
		if err = enc.Close(); err != nil {
			return err
		}
		if len(compressed) < len(raw) {
			payload, codec = compressed, 1
		}
	}
	header := binary.AppendUvarint(nil, uint64(len(payload)+frameHeader))
	header = append(header, kind, codec)
	header = binary.LittleEndian.AppendUint32(header, uint32(len(raw))) // #nosec G115 -- bounded by the service limit
	header = binary.LittleEndian.AppendUint32(header, frameHeader)
	if _, err := w.Write(header); err != nil {
		return err
	}
	n, err := w.Write(payload)
	if s, ok := w.(observedStream); ok {
		s.metrics.Payload.WithLabelValues("outbound").Add(float64(n))
	}
	return err
}

func readFrame(r *bufio.Reader, kind byte, maximum uint32, compress bool) ([]byte, error) {
	return readScopedFrame(r, kind, maximum, compress, nil)
}
func readScopedFrame(r *bufio.Reader, kind byte, maximum uint32, compress bool, scope network.StreamScope) ([]byte, error) {
	read, err := readObject(r, kind, maximum, compress, scope, nil)
	if err != nil {
		return nil, err
	}
	return read.decode()
}

// Return at the complete encoded-object boundary. The receiver timestamps and
// linearizes arrival before executing the bounded decoder.
type encodedObject struct {
	at     uint64
	empty  bool
	decode func() ([]byte, error)
}

func readObject(r *bufio.Reader, kind byte, maximum uint32, compress bool, scope network.StreamScope, complete func() uint64) (*encodedObject, error) {
	n, err := frameLength(r, maximum)
	if err != nil {
		return nil, err
	}
	var h [frameHeader]byte
	if _, err = io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	size := binary.LittleEndian.Uint32(h[2:])
	if h[0] != kind || binary.LittleEndian.Uint32(h[6:]) != frameHeader || uint64(size) > uint64(maximum) {
		return nil, errors.New("invalid wire header")
	}
	if (h[1] == 0 && uint64(size) != n-frameHeader) || (h[1] != 0 && (h[1] != 1 || !compress || uint64(size) <= n-frameHeader)) {
		return nil, errors.New("invalid service codec or length")
	}
	if scope != nil {
		memory := int(n - frameHeader) // #nosec G115 -- frameLength limits n to the service budget
		if h[1] != 0 {
			memory += int(size)
		}
		if err := scope.ReserveMemory(memory, network.ReservationPriorityHigh); err != nil {
			return nil, err
		}
		// The stream scope releases its reservations when the request finishes.
	}
	payload := make([]byte, n-frameHeader)
	obs, observed := scope.(observedScope)
	reveal := obs.reveal && len(payload) > 0 && (kind == responseFrame || kind == windowClosedFrame)
	if reveal {
		if _, err := r.Peek(1); err != nil {
			return nil, err
		}
		obs.metrics.Delivery.WithLabelValues("first_byte").Inc()
	}
	received, err := io.ReadFull(r, payload)
	var at uint64
	if err == nil && complete != nil {
		at = complete()
	}
	if observed {
		obs.metrics.Payload.WithLabelValues("inbound").Add(float64(received))
	}
	if err != nil {
		return nil, err
	}
	if reveal {
		obs.metrics.Delivery.WithLabelValues("body_complete").Inc()
	}
	return &encodedObject{at: at, empty: size == 0, decode: func() ([]byte, error) {
		return decodePayload(h[1], payload, size, maximum)
	}}, nil
}

type ContentRef struct {
	Kind, Version uint16
	Length        uint64
	Hash          common.Hash
}

func Content(instance common.Hash, kind, version uint16, raw []byte) ContentRef {
	h := contentHasher(instance, kind, version)
	_, _ = h.Write(raw)
	return ContentRef{kind, version, uint64(len(raw)), common.BytesToHash(h.Sum(nil))}
}
func contentHasher(instance common.Hash, kind, version uint16) crypto.KeccakState {
	var domain [32]byte
	copy(domain[:], "METIS_WIRE_CONTENT")
	fields := binary.LittleEndian.AppendUint16(nil, kind)
	fields = binary.LittleEndian.AppendUint16(fields, version)
	h := crypto.NewKeccakState()
	_, _ = h.Write(domain[:])
	_, _ = h.Write(instance[:])
	_, _ = h.Write(fields)
	return h
}
func (r ContentRef) ChunkHash(position uint64, chunk []byte) common.Hash {
	var domain [32]byte
	copy(domain[:], "METIS_WIRE_CHUNK")
	fields := binary.LittleEndian.AppendUint16(nil, r.Kind)
	fields = binary.LittleEndian.AppendUint16(fields, r.Version)
	fields = binary.LittleEndian.AppendUint64(fields, r.Length)
	fields = append(fields, r.Hash[:]...)
	fields = binary.LittleEndian.AppendUint64(fields, position)
	fields = binary.LittleEndian.AppendUint64(fields, uint64(len(chunk)))
	return crypto.Keccak256Hash(domain[:], fields, chunk)
}

func frameLength(r *bufio.Reader, maximum uint32) (uint64, error) {
	var prefix [binary.MaxVarintLen64]byte
	for i := range prefix {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		prefix[i] = b
		if b >= 128 {
			continue
		}
		n, used := binary.Uvarint(prefix[:i+1])
		if used != i+1 || !bytes.Equal(binary.AppendUvarint(nil, n), prefix[:i+1]) || n < frameHeader || n > uint64(maximum+frameHeader) {
			return 0, errors.New("invalid frame length")
		}
		return n, nil
	}
	return 0, errors.New("overflowing frame length")
}

func decodePayload(codec byte, payload []byte, size, maximum uint32) ([]byte, error) {
	if codec == 0 {
		return payload, nil
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(maximum)), zstd.WithDecodeAllCapLimit(true))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	raw, err := dec.DecodeAll(payload, make([]byte, 0, size))
	if err != nil || len(raw) != int(size) {
		return nil, errors.New("invalid compressed object")
	}
	return raw, nil
}

// A short final data frame ends the byte stream before its terminal status.
// This also delimits exact multiples of the chunk size with an empty frame.
func writeTransactions(w io.Writer, data []byte) error {
	if len(data) > TxResponseLimit {
		return errors.New("transaction response exceeds budget")
	}
	for len(data) >= TxChunkSize {
		if err := writeFrame(w, responseFrame, data[:TxChunkSize], TxChunkSize, true); err != nil {
			return err
		}
		data = data[TxChunkSize:]
	}
	return writeFrame(w, responseFrame, data, TxChunkSize, true)
}
func readTransactions(r *bufio.Reader, scope network.StreamScope) ([]byte, error) {
	var data []byte
	for {
		part, err := readScopedFrame(r, responseFrame, min(TxChunkSize, uint32(TxResponseLimit-len(data))), true, scope) // #nosec G115 -- each append is bounded by remaining response budget
		if err != nil {
			return nil, err
		}
		data = append(data, part...)
		if len(part) < TxChunkSize {
			return data, nil
		}
	}
}
