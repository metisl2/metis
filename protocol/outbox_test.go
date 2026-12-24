package protocol

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestOutboxRequestOpening(t *testing.T) {
	domain, root := common.HexToHash("0x1234"), common.HexToHash("0x9876")
	raw := make([]byte, 97)
	raw[0] = OutboxRequestType
	copy(raw[1:33], domain[:])
	copy(raw[33:65], root[:])
	binary.BigEndian.PutUint64(raw[89:], 1<<40)
	hub := []byte{HubRequestType, 1}
	countOverflow := bytes.Clone(raw)
	countOverflow[88] = 1
	for _, tc := range []struct {
		name           string
		requests       [][]byte
		domain         common.Hash
		present, valid bool
	}{
		{"disabled", [][]byte{hub}, common.Hash{}, false, true},
		{"outbox", [][]byte{raw}, domain, true, true},
		{"with Hub", [][]byte{hub, raw}, domain, true, true},
		{"unknown family", [][]byte{{0x73, 1}}, domain, false, false},
		{"wrong order", [][]byte{raw, hub}, domain, false, false},
		{"duplicate", [][]byte{raw, raw}, domain, false, false},
		{"empty family", [][]byte{{HubRequestType}, raw}, domain, false, false},
		{"wrong identity", [][]byte{raw}, root, false, false},
		{"count exceeds uint64", [][]byte{countOverflow}, domain, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := OutboxFromRequests(tc.requests, tc.domain)
			if (err == nil) != tc.valid {
				t.Fatalf("unexpected opening result: %+v, %v", got, err)
			}
			if err != nil {
				return
			}
			want := OutboxCheckpoint{}
			if tc.present {
				want = OutboxCheckpoint{Present: true, Identity: domain, Root: root, Count: 1 << 40}
			}
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestPresentEmptyOutbox(t *testing.T) {
	domain := common.Hash{1}
	family := make([]byte, 97)
	family[0] = OutboxRequestType
	copy(family[1:33], domain[:])
	got, err := OutboxFromRequests([][]byte{family}, domain)
	if err != nil || got != (OutboxCheckpoint{Present: true, Identity: domain}) {
		t.Fatal("present empty checkpoint differs", got, err)
	}
	family[64] = 1
	if _, err = OutboxFromRequests([][]byte{family}, domain); err == nil {
		t.Fatal("accepted nonzero empty root")
	}
}
