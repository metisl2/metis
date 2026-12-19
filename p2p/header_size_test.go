package p2p

import (
	"bufio"
	"bytes"
	"os"
	"slices"
	"testing"

	"github.com/metisl2/metis/protocol"
)

// The range response must fit its uncompressed control frame with a full page
// of V1 signatures. Repeat one real header to isolate the transport budget.
func TestSignedHeaderPageBudget(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	header := protocol.SignedHeader{Header: record.Header, Signature: record.Signature}
	encoded, err := protocol.MarshalSSZ(&header.Header)
	if err != nil || len(encoded) != 185 {
		t.Fatal("result header size", len(encoded), err)
	}
	signed, err := protocol.MarshalSSZ(&header)
	if err != nil || len(signed) != 3498 {
		t.Fatal("signed header size", len(signed), err)
	}
	page := HeaderPage{First: 1, Head: record.Open.Parent, Headers: slices.Repeat([]protocol.SignedHeader{header}, HeaderPageSize)}
	payload, err := protocol.MarshalSSZ(&page)
	// First, Head, list offset, then 16 variable element offsets and headers.
	if err != nil || len(payload) != 8+152+4+16*(4+3498) {
		t.Fatal("header page size", len(payload), err)
	}
	var stream bytes.Buffer
	m := HeadersByRange
	if err := writeFrame(&stream, responseFrame, payload, m.responseLimit, m.compressResponse); err != nil {
		t.Fatal(err)
	}
	if stream.Len() != 56209 {
		t.Fatalf("expected uncompressed page with 3-byte length and 10-byte frame header, got %d bytes", stream.Len())
	}
	frame, err := readFrame(bufio.NewReader(&stream), responseFrame, m.responseLimit, m.compressResponse)
	if err != nil || !bytes.Equal(frame, payload) {
		t.Fatal("framed header page", err)
	}
	var got HeaderPage
	if err := protocol.UnmarshalSSZ(&got, frame); err != nil || len(got.Headers) != 16 {
		t.Fatal("received header page", err)
	}
	for _, h := range got.Headers {
		if h.Header.ExecutionTime != record.Open.ExecutionTime || !bytes.Equal(h.Signature, record.Signature) {
			t.Fatal("range response changed the signed time or signature")
		}
	}
}
