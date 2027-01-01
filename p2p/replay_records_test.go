package p2p

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	lpcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type replayFixture struct {
	input protocol.ReplayRecord
	last  common.Hash
}

func (f replayFixture) Head() protocol.Head {
	return protocol.Head{H: f.input.Header.Height, BlockID: f.last}
}
func (f replayFixture) FirstRecord() uint64 { return f.input.Header.Height }
func (f replayFixture) InstalledRecord(uint64) ([]byte, error) {
	return nil, storage.ErrSignedRecordUnavailable
}
func (f replayFixture) BlockIDAt(h uint64) (common.Hash, error) {
	switch h {
	case f.input.Header.Height:
		return f.last, nil
	case f.input.Header.Height - 1:
		return f.input.Header.ParentID, nil
	default:
		return common.Hash{}, errors.New("missing height")
	}
}
func (f replayFixture) InstalledReplay(h uint64) (protocol.ReplayRecord, error) {
	if h != f.input.Header.Height {
		return protocol.ReplayRecord{}, errors.New("missing height")
	}
	return f.input, nil
}

type failedSignedRead struct {
	replayFixture
	err error
}

func (f failedSignedRead) InstalledRecord(uint64) ([]byte, error) {
	return nil, f.err
}

func TestCanonicalReplayTransport(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	input, err := record.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := jsonfile.Read[struct {
		Manifest da.BatchManifest
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	source := replayFixture{input, fixture.Manifest.LastBlockID}
	// Bind the sender independently of the receiver's download checks.
	instance, h := input.Header.NetworkInstanceID, input.Header.Height
	readErr := errors.New("signed record read failed")
	if _, err := (AvailabilityRequest{Height: h}).page(failedSignedRead{source, readErr}, instance); !errors.Is(err, readErr) {
		t.Fatal("read failure advertised as signature absence", err)
	}
	bad := source
	bad.last[0] ^= 1
	if _, err := (AvailabilityRequest{Height: h}).page(bad, instance); !errors.Is(err, ErrInvalidBundle) {
		t.Fatal("offered a record inconsistent with the installed BlockID", err)
	}
	bad = source
	bad.input.Header.BodyRoot[0] ^= 1
	header, err := protocol.HashTreeRoot(&bad.input.Header)
	if err != nil {
		t.Fatal(err)
	}
	bad.last = common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(header)))
	if _, _, err := transportReplay(bad, instance, h); !errors.Is(err, ErrInvalidBundle) {
		t.Fatal("served a matching header with a different body", err)
	}
	var hosts []*Host
	for range 2 {
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h, err := NewPublic(key, consensus.RouteAuthority{Instance: input.Header.NetworkInstanceID}, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		hosts = append(hosts, h)
	}
	client, server := hosts[0], hosts[1]
	manifests := da.SettledManifests{fixture.Manifest}
	commitment, err := manifests.ID()
	if err != nil {
		t.Fatal(err)
	}
	abi, err := manifests.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.checkedManifests(abi, commitment); err != nil {
		t.Fatal(err)
	}
	commitment[0] ^= 1
	if _, err := server.checkedManifests(abi, commitment); !errors.Is(err, ErrInvalidBundle) {
		t.Fatal("served a different BatchCommitment", err)
	}
	archive := server.ServeHistory(func(uint64) (storage.ReplayBundle, error) {
		return storage.ReplayBundle{}, storage.ErrSignedRecordUnavailable
	})
	archive.ServeReplayRecords(func() CanonicalReplaySource { return source })
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
		t.Fatal(err)
	}
	encoded, err := protocol.MarshalSSZ(&input)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := protocol.ReplayRecordHash(input.Header.Height, encoded)
	if err != nil {
		t.Fatal(err)
	}
	q := ReplayRecordRequest{RecordHash: hash, Height: input.Header.Height, Parent: input.Header.ParentID, BlockID: source.last}
	hint, err := client.HistoryAvailability(t.Context(), server.ID(), AvailabilityRequest{Height: q.Height})
	if err != nil || hint.Record != q || hint.HasRawSignatures {
		t.Fatal("wrong unsigned availability", hint, err)
	}
	if _, err := client.HistoryAvailability(t.Context(), server.ID(), AvailabilityRequest{Height: q.Height, ViewHeight: hint.ViewHeight, ViewBlockID: common.Hash{9}}); err == nil {
		t.Fatal("served a changed view")
	}
	got, err := client.FetchReplayRecord(t.Context(), server.ID(), q)
	if err != nil {
		t.Fatal(err)
	}
	if !input.EqualInputs(got) {
		t.Fatal("record changed")
	}
	if _, err := client.FetchBundle(t.Context(), server.ID(), q.Height); err == nil {
		t.Fatal("unsigned object served as signed bundle")
	}
	q.Parent[0] ^= 1
	if _, err := client.FetchReplayRecord(t.Context(), server.ID(), q); err == nil {
		t.Fatal("accepted unrelated parent")
	}

	hint.Record.BlockID[0] ^= 1
	server.Handle(historyAvailability, func(peer.ID, []byte) ([]byte, error) { return protocol.MarshalSSZ(&hint) })
	pinned := AvailabilityRequest{Height: hint.ViewHeight, ViewHeight: hint.ViewHeight, ViewBlockID: hint.ViewBlockID}
	if _, err := client.HistoryAvailability(t.Context(), server.ID(), pinned); !errors.Is(err, ErrInvalidBundle) {
		t.Fatal("record at the selected head must match its BlockID", err)
	}
}

func TestSignatureProofChunkFailover(t *testing.T) {
	id := common.Hash{1}
	j := protocol.SignaturePublicValues{NetworkInstanceID: id, ProtocolVersion: 1, SignatureProofVersion: 1, StartHeight: 1, EndHeight: 1, ParentBlockID: id, LastBlockID: id, AuthListCommitment: id}
	a := &protocol.ProofArtifact{Kind: protocol.SignatureRangeProof, ProgramID: id, VerifyingKeyID: id, FormatID: id, PublicValues: j.Bytes(), Proof: make([]byte, chunkBytes+1)}
	var hosts [3]*Host
	for i := range hosts {
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		host, err := NewPublic(key, consensus.RouteAuthority{Instance: id}, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = host.Close() })
		hosts[i] = host
		if i == 0 {
			continue
		}
		server := host.ServeHistory(func(uint64) (storage.ReplayBundle, error) { return storage.ReplayBundle{}, ErrMissingHistory })
		server.ServeSignatureEvidence(func(uint64) (*protocol.ProofArtifact, error) { return a, nil }, nil)
		if _, err := server.signatureObject(2); !errors.Is(err, ErrInvalidBundle) {
			t.Fatal("offered a proof outside its interval", err)
		}
		host.Handle(Chunk, func(p peer.ID, raw []byte) ([]byte, error) {
			var q ChunkRequest
			if err := Decode(raw, &q); err != nil {
				return nil, err
			}
			if (i == 1 && q.Position > 0) || (i == 2 && q.Position == 0) {
				return nil, ErrMissingHistory
			}
			return server.Chunk(p, raw)
		})
		if err := hosts[0].Connect(t.Context(), peer.AddrInfo{ID: host.ID(), Addrs: host.Addrs()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hosts[0].FetchSignatureEvidence(t.Context(), hosts[1].ID(), 1, chunkBytes+1, 1, false); err == nil {
		t.Fatal("first Archive lacks a complete proof")
	}
	if _, err := hosts[0].FetchSignatureEvidence(t.Context(), hosts[2].ID(), 1, chunkBytes+1, 1, false); err == nil {
		t.Fatal("second Archive lacks a complete proof")
	}
	got, err := hosts[0].FetchSignatureEvidence(t.Context(), hosts[1].ID(), 1, chunkBytes+1, 1, true)
	if err != nil || !bytes.Equal(got.Proof, a.Proof) {
		t.Fatal("did not resume the same proof at the missing chunk", err)
	}
}
