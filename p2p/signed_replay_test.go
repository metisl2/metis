package p2p

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestSignedReplayWireVector(t *testing.T) {
	v, err := jsonfile.Read[struct {
		RoleRoutesSSZ hexutil.Bytes
		Instance      common.Hash
		SignedReplay  struct {
			Record, Source, SSZ, PublicationSSZ hexutil.Bytes
			ContentKind                         uint16
			ContentHash                         common.Hash
		}
		ArchiveWitnessRelay struct {
			Height            uint64
			SSZ, AlternateSSZ hexutil.Bytes
		}
	}]("../spec/testvectors/public-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	vector := v.SignedReplay
	input := storage.SignedReplay{Record: vector.Record, Source: vector.Source}
	raw, err := protocol.MarshalSSZ(&input)
	if err != nil || !bytes.Equal(raw, vector.SSZ) {
		t.Fatal("signed replay differs from the independent SSZ vector", err)
	}
	h := Host{instance: v.Instance}
	obj, err := h.historyObject(raw, signedReplayType)
	if err != nil || obj.Manifest.Content.Kind != vector.ContentKind || obj.Manifest.Content.Hash != vector.ContentHash {
		t.Fatal("signed replay manifest differs from the independent content reference", err)
	}
	publication := ReplayPublication{
		Route: protocol.SignedRoute{
			Record: protocol.RolePeerRecord{
				Instance: v.Instance, Role: 1, KeyID: protocol.Hash(bytes.Repeat([]byte{0x0b}, 32)),
				Peer: []byte{8, 9, 10}, Issued: 30, Expires: 150,
			},
			Signature: []byte{12, 13, 14},
		},
		Replay: input,
	}
	raw, err = protocol.MarshalSSZ(&publication)
	if err != nil || !bytes.Equal(raw, vector.PublicationSSZ) {
		t.Fatal("publication differs from the independent SSZ vector", err)
	}

	routes, err := protocol.MarshalSSZ(&roleRoutes{Routes: []protocol.SignedRoute{publication.Route}})
	if err != nil || !bytes.Equal(routes, v.RoleRoutesSSZ) {
		t.Fatal("wrong role route list SSZ", err)
	}
	publication.Route.Record.Peer = make([]byte, 64)
	publication.Route.Signature = make([]byte, 65536)
	publication.Replay.Record = make([]byte, protocol.MaxRecordBytes)
	publication.Replay.Source = make([]byte, storage.ReplaySourceLimit)
	raw, err = protocol.MarshalSSZ(&publication)
	if err != nil || len(raw) != int(Publish.requestLimit) {
		t.Fatalf("maximum publication is %d bytes, limit %d: %v", len(raw), Publish.requestLimit, err)
	}

	request, err := protocol.MarshalSSZ(&v.ArchiveWitnessRelay.Height)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = protocol.MarshalSSZ(&archiveWitnessRequest{Kind: relayBundleManifest, Request: request})
	if err != nil || !bytes.Equal(raw, v.ArchiveWitnessRelay.SSZ) {
		t.Fatal("archive Witness relay request differs from the independent SSZ vector", err)
	}
	for _, kind := range []uint8{relayBundleManifest, relayBundleManifest | relayAlternate, 0x80, 0x84} {
		q := archiveWitnessRequest{Kind: kind, Request: request}
		m, h, err := q.historyRoute()
		if kind == 0x80 || kind == 0x84 {
			if err == nil {
				t.Fatalf("accepted reserved selector %#x", kind)
			}
			continue
		}
		if err != nil || m != History || h != v.ArchiveWitnessRelay.Height {
			t.Fatal("relay decoded another request", err)
		}
		if kind == relayBundleManifest|relayAlternate {
			raw, err = protocol.MarshalSSZ(&q)
			if err != nil || !bytes.Equal(raw, v.ArchiveWitnessRelay.AlternateSSZ) {
				t.Fatal("alternate Archive relay request differs from SSZ vector", err)
			}
		}
	}
}
