package statefile

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"
)

// Writer does not own its destination. Close finalizes the file; Abort releases
// codec resources without publishing a valid footer. Errors permanently poison it.
type Writer struct {
	ctx          context.Context
	blocks       *blockWriter
	digest       hash.Hash
	state        *validator
	source       common.Hash
	dump         bool
	err          error
	closed       bool
	recordHeader [6]byte
	payload      [maxFixedPayload]byte
}

// NewWriter writes a preamble and creates a deterministic bounded encoder.
func NewWriter(ctx context.Context, out io.Writer, headerRLP []byte, metadata Metadata, compression string) (*Writer, error) {
	if ctx == nil || out == nil {
		return nil, errors.New("nil writer context or destination")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if compression == "" {
		compression = CompressionZstd
	}
	if compression != CompressionNone && compression != CompressionZstd {
		return nil, errors.New("unsupported compression")
	}
	h, err := validateHeader(headerRLP, metadata)
	if err != nil {
		return nil, err
	}
	p, err := rlp.EncodeToBytes(headerWire{headerRLP, metadata})
	if err != nil {
		return nil, err
	}
	if len(p) > MaxMetadataSize {
		return nil, errors.New("header too large")
	}
	prefix := make([]byte, 13)
	copy(prefix, magic[:])
	if compression == CompressionZstd {
		prefix[8] = 1
	}
	binary.BigEndian.PutUint32(prefix[9:], uint32(len(p))) // #nosec G115 -- Header length is checked against MaxMetadataSize above.
	digest := sha256.New()
	for _, b := range [][]byte{prefix, p} {
		if err := writeAll(out, b); err != nil {
			return nil, err
		}
		_, _ = digest.Write(b)
	}
	blocks, err := newBlockWriter(out, compression == CompressionZstd)
	if err != nil {
		return nil, err
	}
	return &Writer{ctx: ctx, blocks: blocks, digest: digest, state: newValidator(), source: h.Root, dump: metadata.IndexVersion == 0}, nil
}

// WriteRecord validates and appends an account, storage or code record.
func (w *Writer) WriteRecord(r Record) error {
	if w.closed {
		return errors.New("writer closed")
	}
	if w.err != nil {
		return w.err
	}
	if err := w.ctx.Err(); err != nil {
		w.err = err
		return err
	}
	var err error
	if r.Kind == CodeEntry {
		err = w.writeCode(&r)
	} else {
		var p []byte
		p, err = encodeRecord(&r, &w.payload)
		if err == nil {
			err = w.state.accept(&r)
		}
		if err == nil {
			err = w.writeParts(r.Kind, true, p)
		}
	}
	w.err = err
	return err
}

// writeCode streams the hash and the bytecode as one payload without first
// joining them in a second buffer.
func (w *Writer) writeCode(r *Record) error {
	if len(r.Code) == 0 || len(r.Code) > MaxCodeSize {
		return errors.New("invalid code length")
	}
	if err := w.state.accept(r); err != nil {
		return err
	}
	// The hash is framed from the writer's scratch, not from the record: a
	// slice of the record handed to the digest would move every record passed
	// to WriteRecord onto the heap.
	hash := append(w.payload[:0], r.CodeHash[:]...)
	return w.writeParts(CodeEntry, true, hash, r.Code)
}

// writeParts frames the concatenation of parts as one record payload.
func (w *Writer) writeParts(k Kind, hashed bool, parts ...[]byte) error {
	size := 0
	for _, p := range parts {
		size += len(p)
	}
	h := w.recordHeader[:]
	h[0] = byte(k)
	n := binary.PutUvarint(h[1:], uint64(size))
	if err := w.emit(h[:1+n], hashed); err != nil {
		return err
	}
	for _, p := range parts {
		if err := w.emit(p, hashed); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) emit(b []byte, hashed bool) error {
	if hashed {
		_, _ = w.digest.Write(b)
	}
	for len(b) > 0 {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		n := min(len(b), blockSize)
		if err := writeAll(w.blocks, b[:n]); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// Close validates the summary and writes the checksum and stream terminator.
func (w *Writer) Close(summary Summary) error {
	if w.closed {
		return errors.New("writer closed")
	}
	w.closed = true
	defer w.blocks.abort()
	if w.err != nil {
		return w.err
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if err := w.state.finish(summary, w.source); err != nil {
		return err
	}
	if w.dump {
		if err := validateDumpSummary(summary); err != nil {
			return err
		}
	}
	p, err := rlp.EncodeToBytes(summary)
	if err != nil {
		return err
	}
	if len(p) > MaxMetadataSize {
		return errors.New("summary too large")
	}
	_, _ = w.digest.Write(p)
	p = append(p, w.digest.Sum(nil)...)
	if err := w.writeParts(Footer, false, p); err != nil {
		return err
	}
	return w.blocks.close()
}

// Abort releases encoder resources without finishing the file.
func (w *Writer) Abort() {
	if !w.closed {
		w.closed = true
		w.blocks.abort()
	}
}
