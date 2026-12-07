package p2p

import (
	"bytes"
	"crypto/rand"
	"io"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
)

func TestRecoverySnapshotPages(t *testing.T) {
	var hosts [2]*Host
	for i := range hosts {
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h, err := NewPublic(key, consensus.RouteAuthority{}, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		hosts[i] = h
	}
	client, archive := hosts[0], hosts[1]
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: archive.ID(), Addrs: archive.Addrs()}); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{snapshotPageBytes, snapshotPageBytes + 1} {
		data := bytes.Repeat([]byte{42}, size)
		accepted, registered := common.Hash{1}, common.Hash{2}
		archive.ServeRecoverySnapshots(func(gotAccepted, gotRegistered common.Hash, offset int64, page []byte) (int, error) {
			if gotAccepted != accepted || gotRegistered != registered {
				return 0, io.ErrUnexpectedEOF
			}
			return bytes.NewReader(data).ReadAt(page, offset)
		})
		var download bytes.Buffer
		if err := client.FetchRecoverySnapshot(t.Context(), archive.ID(), accepted, registered, &download); err != nil || !bytes.Equal(download.Bytes(), data) {
			t.Fatalf("snapshot size %d, downloaded %d: %v", size, download.Len(), err)
		}
		if err := client.FetchRecoverySnapshot(t.Context(), archive.ID(), accepted, common.Hash{3}, io.Discard); err == nil {
			t.Fatal("accepted a different snapshot identity")
		}
	}
}
