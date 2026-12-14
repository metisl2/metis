package p2p

import (
	"bufio"
	"bytes"
	"crypto/sha3"
	"errors"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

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
	if err := writeFrame(&out, responseFrame, raw, protocol.MaxCandidateBytes, true); err != nil {
		t.Fatal(err)
	}
	valid := out.Bytes()
	for _, tc := range []struct {
		name  string
		data  []byte
		allow bool
		limit uint32
	}{
		{"truncated", valid[:len(valid)-1], true, protocol.MaxCandidateBytes}, {"compression forbidden", valid, false, protocol.MaxCandidateBytes}, {"declared original exceeds limit", valid, true, 512}, {"nonminimal prefix", append([]byte{valid[0] | 128, 0}, valid[1:]...), true, protocol.MaxCandidateBytes}, {"overflow", bytes.Repeat([]byte{255}, 10), true, protocol.MaxCandidateBytes},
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

func TestLargeReplayStreams(t *testing.T) {
	server, client := newTransportPeer(t), newTransportPeer(t)
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
		t.Fatal(err)
	}
	// Exercise both wire buffers on a partially compressible recovery response.
	record := make([]byte, protocol.MaxRecordBytes)
	copy(record, sha3.SumSHAKE256([]byte("record"), len(record)-(1<<20)))
	server.Handle(Recover, func(peer.ID, []byte) ([]byte, error) { return record, nil })
	got, err := client.Call(t.Context(), server.ID(), Recover, []byte{1})
	if err != nil || !bytes.Equal(got, record) {
		t.Errorf("recover: received %d bytes, %v", len(got), err)
	}
	publication := make([]byte, replayPublicationLimit)
	server.Handle(Publish, func(_ peer.ID, raw []byte) ([]byte, error) {
		if bytes.Equal(raw, publication) {
			return []byte{1}, nil
		}
		return nil, nil
	})
	got, err = client.Call(t.Context(), server.ID(), Publish, publication)
	if err != nil || !bytes.Equal(got, []byte{1}) {
		t.Errorf("publish: acknowledgement %x, %v", got, err)
	}
}

func TestBidFrameCutoff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  byte
		limit uint32
	}{
		{"Open", responseFrame, Open.responseLimit}, {"BidUpdate", requestFrame, BidUpdate.requestLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			payload := []byte{10, 12}
			if err := writeFrame(&wire, tc.kind, payload, tc.limit, false); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{"complete", "late", "incomplete"} {
				t.Run(mode, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r, w := net.Pipe()
						defer func() { _ = r.Close(); _ = w.Close() }()
						cutoff := time.Now().Add(time.Second)
						if mode == "incomplete" {
							if err := r.SetReadDeadline(cutoff); err != nil {
								t.Fatal(err)
							}
						}
						complete, release := make(chan struct{}), make(chan struct{})
						result := make(chan error, 1)
						go func() {
							frame, err := readObject(bufio.NewReader(r), tc.kind, tc.limit, false, nil, func() uint64 {
								at := uint64(time.Now().Unix())
								close(complete)
								<-release
								return at
							})
							if err == nil {
								raw, decodeErr := frame.decode()
								if decodeErr != nil || !bytes.Equal(raw, payload) || (frame.at < uint64(cutoff.Unix())) != (mode == "complete") {
									err = errors.New("wrong receipt time or payload")
								}
							}
							result <- err
						}()
						data := wire.Bytes()
						if _, err := w.Write(data[:len(data)-1]); err != nil {
							t.Fatal(err)
						}
						synctest.Wait()
						select {
						case <-complete:
							t.Fatal("partial frame timestamped")
						default:
						}
						if mode == "incomplete" {
							if err := <-result; !errors.Is(err, os.ErrDeadlineExceeded) {
								t.Fatal(err)
							}
							return
						}
						if mode == "late" {
							time.Sleep(time.Until(cutoff))
						}
						if _, err := w.Write(data[len(data)-1:]); err != nil {
							t.Fatal(err)
						}
						<-complete
						if mode == "complete" {
							time.Sleep(time.Until(cutoff))
						}
						close(release)
						if err := <-result; err != nil {
							t.Fatal(err)
						}
					})
				})
			}
		})
	}
}
