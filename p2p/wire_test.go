package p2p

import (
	"bufio"
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

const fixtureSignatureBytes = 3309

func maximumSelectionPacket() SelectionPacket {
	signature := make(protocol.NativeSignature, fixtureSignatureBytes)
	rec := protocol.Record{
		Winner: protocol.SignedBid{Signature: signature}, Signature: signature,
		Selection: protocol.Selection{SignedTime: 1},
	}
	recovery := protocol.DeliveryRecovery{
		RecoveryRound: 1,
		Notice: &protocol.SignedRecoveryNotice{
			Notice:                           protocol.RecoveryNotice{RecoveryRound: 1},
			OriginalHeightValidatorSignature: signature,
		},
	}
	return SelectionPacket{Record: protocol.AuctionRecord{Record: rec, Recovery: recovery, OpenSignature: signature, SelectionSignature: signature}, Plan: make([]byte, 1024)}
}

func TestMaximumAuctionFrames(t *testing.T) {
	packet := maximumSelectionPacket()
	route := protocol.SignedRoute{Signature: make(protocol.NativeSignature, fixtureSignatureBytes), Record: protocol.RolePeerRecord{Peer: make([]byte, 64)}}
	snapshot := packet.Record.PublicAuction(packet.Plan)
	checkAuctionFrame(t, deliveryStream, requestFrame, &selectionRequest{Route: route, Packet: packet})
	checkAuctionFrame(t, AuctionPublication, requestFrame, &AuctionEnvelope{Route: route, Auction: snapshot})
	checkAuctionFrame(t, AuctionObject, responseFrame, &snapshot)
}

func TestCompletedNoticeCache(t *testing.T) {
	var store AuctionStore
	packet := maximumSelectionPacket()
	snapshot := packet.Record.PublicAuction(packet.Plan)
	snapshot.Open.Height = 1
	first, err := AuctionReference(&snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutVerified(first, &snapshot); err != nil {
		t.Fatal(err)
	}
	store.Installed(first.Height)
	if store.Read(first) != nil || len(store.Inventory(first.Height).Refs) != 0 || store.publicObject(first) == nil {
		t.Fatal("installation should retain the Notice only for public object retrieval")
	}
	var latest AuctionRef
	for range completedNoticeCacheSize {
		snapshot.Open.Height++
		latest, err = AuctionReference(&snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PutCompletedNotice(latest, &snapshot); err != nil {
			t.Fatal(err)
		}
	}
	if store.publicObject(first) != nil || store.publicObject(latest) == nil || len(store.Inventory(latest.Height).Refs) != 0 {
		t.Fatal("completed Notice cache failed to evict or leaked into live inventory")
	}
}

func checkAuctionFrame[T selectionRequest | AuctionEnvelope | protocol.PublicAuction](t *testing.T, m method, kind byte, value *T) {
	t.Helper()
	t.Run(m.name, func(t *testing.T) {
		limit := m.requestLimit
		if kind == responseFrame {
			limit = m.responseLimit
		}
		raw, err := protocol.MarshalSSZ(value)
		if err != nil {
			t.Fatal(err)
		}
		var wire bytes.Buffer
		if err = writeFrame(&wire, kind, raw, limit, false); err != nil {
			t.Fatal(err)
		}
		got, err := readFrame(bufio.NewReader(&wire), kind, limit, false)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("auction payload of %d bytes: %v", len(raw), err)
		}
		if err = Decode(got, new(T)); err != nil {
			t.Fatal(err)
		}
		t.Logf("%d SSZ bytes", len(raw))
	})
}

func TestFrameBoundaries(t *testing.T) {
	var out bytes.Buffer
	raw := bytes.Repeat([]byte("original"), 512)
	if err := writeFrame(&out, responseFrame, raw, candidateLimit, true); err != nil {
		t.Fatal(err)
	}
	valid := out.Bytes()
	for _, tc := range []struct {
		name  string
		data  []byte
		allow bool
		limit uint32
	}{
		{"truncated", valid[:len(valid)-1], true, candidateLimit}, {"compression forbidden", valid, false, candidateLimit}, {"declared original exceeds limit", valid, true, 512}, {"nonminimal prefix", append([]byte{valid[0] | 128, 0}, valid[1:]...), true, candidateLimit}, {"overflow", bytes.Repeat([]byte{255}, 10), true, candidateLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := readFrame(bufio.NewReader(bytes.NewReader(tc.data)), responseFrame, tc.limit, tc.allow); err == nil {
				t.Fatal("accepted invalid frame")
			}
		})
	}
	a := Content(common.Hash{}, 1, 1, raw)
	if a.Hash == Content(common.Hash{1}, 1, 1, raw).Hash || a.Hash == Content(common.Hash{}, 2, 1, raw).Hash || a.ChunkHash(0, raw) == a.ChunkHash(1, raw) {
		t.Fatal("content or chunk domain collision")
	}
}

func TestUncompressedControlObjects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     byte
		limit    uint32
		compress bool
	}{
		{"header page", responseFrame, HeadersByRange.responseLimit, HeadersByRange.compressResponse},
		{"replay publication", requestFrame, Publish.requestLimit, Publish.compressRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := bytes.Repeat([]byte{0x31}, 2048)
			var encoded bytes.Buffer
			if err := writeFrame(&encoded, tc.kind, raw, tc.limit, tc.compress); err != nil {
				t.Fatal(err)
			}
			got, err := readFrame(bufio.NewReader(&encoded), tc.kind, tc.limit, false)
			if err != nil || !bytes.Equal(got, raw) {
				t.Fatal("sender did not use NONE", err)
			}
			if err := writeFrame(&encoded, tc.kind, raw, tc.limit, true); err != nil {
				t.Fatal(err)
			}
			if _, err := readFrame(bufio.NewReader(&encoded), tc.kind, tc.limit, tc.compress); err == nil {
				t.Fatal("accepted compressed control object")
			}
		})
	}
}

func TestTransactionResponseFrames(t *testing.T) {
	for _, size := range []int{0, TxChunkSize - 1, TxChunkSize, TxChunkSize + 1, TxResponseLimit} {
		raw := bytes.Repeat([]byte{0x23}, size)
		var frames bytes.Buffer
		if err := writeTransactions(&frames, raw); err != nil {
			t.Fatal(err)
		}
		wire := frames.Bytes()
		got, err := readTransactions(bufio.NewReader(bytes.NewReader(wire)), nil)
		if err != nil || !bytes.Equal(raw, got) {
			t.Fatalf("size %d: %v", size, err)
		}
		if _, err := readTransactions(bufio.NewReader(bytes.NewReader(wire[:len(wire)-1])), nil); err == nil {
			t.Fatalf("accepted truncated response at %d", size)
		}
	}
	if err := writeTransactions(new(bytes.Buffer), make([]byte, TxResponseLimit+1)); err == nil {
		t.Fatal("oversize response accepted")
	}
}
