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
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

type replayFixture struct {
	input protocol.NativeReplay
	last  common.Hash
}

func (f replayFixture) Head() protocol.Head {
	return protocol.Head{H: f.input.Public().Header().Height, BlockID: f.last}
}
func (f replayFixture) FirstReplay(uint64) (uint64, error) {
	return f.input.Public().Header().Height, nil
}
func (f replayFixture) CanServeCachedReplay(h uint64) (bool, error) {
	return h == f.input.Public().Header().Height, nil
}
func (f replayFixture) ReplayAvailability(h uint64) (protocol.NativeReplay, bool, error) {
	r, err := f.InstalledNativeReplay(h)
	return r, false, err
}
func (f replayFixture) BlockIDAt(h uint64) (common.Hash, error) {
	switch h {
	case f.input.Public().Header().Height:
		return f.last, nil
	case f.input.Public().Header().Height - 1:
		return f.input.Public().Header().ParentID, nil
	default:
		return common.Hash{}, errors.New("missing height")
	}
}
func (f replayFixture) InstalledNativeReplay(h uint64) (protocol.NativeReplay, error) {
	if h != f.input.Public().Header().Height {
		return protocol.NativeReplay{}, errors.New("missing height")
	}
	return f.input, nil
}

func TestReplayCoverageAfterCandidateGap(t *testing.T) {
	// H3 lacks the native candidate. H4 and H5 are available in the H5 view.
	full := protocol.HistoryEvidenceRange{Start: 4, End: 5, ID: common.Hash{1}}
	crossing := protocol.HistoryEvidenceRange{Start: 3, End: 5, ID: common.Hash{2}}
	for _, refs := range [][2]protocol.HistoryEvidenceRange{{crossing, full}, {full, crossing}} {
		s := HistoryServer{coverage: func(uint64) (protocol.HistoryEvidenceRange, protocol.HistoryEvidenceRange, error) {
			return refs[0], refs[1], nil
		}}
		p := AvailabilityPage{FirstReplay: 4, ViewHeight: 5, Record: ReplayRecordRequest{Height: 5}}
		if err := s.addCoverage(&p); err != nil {
			t.Fatal(err)
		}
		for i, got := range []protocol.HistoryEvidenceRange{p.SignatureRange, p.FinalizedRange} {
			want := refs[i]
			if want == crossing {
				want = protocol.HistoryEvidenceRange{}
			}
			if got != want {
				t.Errorf("coverage[%d] = %+v, want %+v", i, got, want)
			}
		}
	}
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
	input, err := record.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := jsonfile.Read[struct {
		Manifest struct{ LastBlockID common.Hash }
	}]("../spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	source := replayFixture{input, fixture.Manifest.LastBlockID}
	var hosts []*Host
	for range 2 {
		key, _, err := lpcrypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		h, err := NewPublic(key, consensus.RouteAuthority{Instance: input.Public().Header().NetworkInstanceID}, ma.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		hosts = append(hosts, h)
	}
	client, server := hosts[0], hosts[1]
	archive := server.ServeHistory(func(uint64) (storage.ReplayBundle, error) {
		return storage.ReplayBundle{}, storage.ErrSignedRecordUnavailable
	})
	archive.ServeReplayRecords(func() CanonicalReplaySource { return source })
	if err := client.Connect(t.Context(), peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}); err != nil {
		t.Fatal(err)
	}
	encoded, err := input.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := protocol.HashNativeRecord(input.Public().Header().Height, encoded)
	if err != nil {
		t.Fatal(err)
	}
	q := ReplayRecordRequest{RecordHash: hash, Height: input.Public().Header().Height, Parent: input.Public().Header().ParentID, BlockID: source.last}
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
	if !input.Equal(*got) {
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

	gapped := hint
	gapped.Record.BlockID = gapped.ViewBlockID
	gapped.FirstReplay, gapped.ViewHeight, gapped.Record.Height = 4, 5, 5
	gapped.FinalizedRange = protocol.HistoryEvidenceRange{Start: 3, End: 5, ID: common.Hash{2}}
	server.Handle(historyAvailability, func(peer.ID, []byte) ([]byte, error) { return protocol.MarshalSSZ(&gapped) })
	pinned.Height, pinned.ViewHeight = 5, 5
	if _, err := client.HistoryAvailability(t.Context(), server.ID(), pinned); !errors.Is(err, ErrInvalidBundle) {
		t.Fatal("accepted coverage starting before the native suffix", err)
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

func BenchmarkReplaySeparationPage(b *testing.B) {
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		b.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		b.Fatal(err)
	}
	f, err := r.NativeReplay()
	if err != nil {
		b.Fatal(err)
	}
	view := replayFixture{input: f, last: common.Hash{1}}
	req := AvailabilityRequest{Height: r.Header.Height}
	var page AvailabilityPage
	for b.Loop() {
		page, err = req.page(view)
	}
	if err != nil || page.HasRawSignatures || page.Record.Height != req.Height {
		b.Fatal(err)
	}
}
