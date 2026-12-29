package da

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

func TestPack(t *testing.T) {
	v, err := jsonfile.Read[struct {
		Source        string
		Input, Packed hexutil.Bytes
		Lengths       []int
		Invalid       []struct {
			Length, Offset int
			Value          byte
			Error          string
		}
	}]("../spec/testvectors/da/blob-packing.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Pack(nil); err == nil {
		t.Fatal("accepted empty batch")
	}
	if _, err := Pack(make([]byte, 33_292_289)); err == nil {
		t.Fatal("accepted oversized batch")
	}
	// No header or gap may interrupt the OP group layout at a Blob boundary.
	blobs, err := Pack(bytes.Repeat(v.Input, 1025))
	var tail kzg4844.Blob
	copy(tail[:], v.Packed)
	if err != nil || len(blobs) != 2 || !bytes.Equal(blobs[0][:], bytes.Repeat(v.Packed, 1024)) || blobs[1] != tail {
		t.Fatalf("OP groups differ from reference across blobs: %v", err)
	}
	for _, n := range v.Lengths {
		input := bytes.Repeat([]byte{0xff}, n)
		blobs, err := Pack(input)
		m := BatchManifest{EncodedLength: uint64(n)}
		want := 1 + (n-1)/130_048
		if err != nil || len(blobs) != want || m.BlobCount() != want {
			t.Fatalf("length %d: got %d blobs and manifest count %d, want %d: %v", n, len(blobs), m.BlobCount(), want, err)
		}
		got, err := Unpack(blobs, n)
		if err != nil || !bytes.Equal(got, input) {
			t.Fatalf("length %d: %v", n, err)
		}
		if _, err := Unpack(blobs, 0); err == nil {
			t.Fatal("accepted zero length")
		}
		if _, err := Unpack(blobs[:len(blobs)-1], n); err == nil {
			t.Fatal("accepted missing blob")
		}
		if _, err := Unpack(append(blobs, kzg4844.Blob{}), n); err == nil {
			t.Fatal("accepted extra blob")
		}
		if n%130_048 != 0 {
			last := &blobs[len(blobs)-1]
			last[len(last)-1] = 1
			if _, err := Unpack(blobs, n); err == nil {
				t.Fatalf("length %d: accepted nonzero padding in final blob", n)
			}
		}
	}
	for _, tc := range v.Invalid {
		blob := []kzg4844.Blob{{}}
		blob[0][tc.Offset] = tc.Value
		if _, err := Unpack(blob, tc.Length); err == nil || err.Error() != tc.Error {
			t.Fatalf("case %+v: %v", tc, err)
		}
	}
}

func TestGroupBits(t *testing.T) {
	if got, err := Pack(make([]byte, 127)); err != nil || got[0] != (kzg4844.Blob{}) {
		t.Fatalf("noncanonical zero group: %v", err)
	}
	for bit := range 127 * 8 {
		var input, decoded [127]byte
		input[bit/8] = 1 << (bit % 8)
		var encoded [128]byte
		packGroup(&encoded, &input)
		if err := unpackGroup(&decoded, &encoded); err != nil || input != decoded {
			t.Fatalf("bit %d: %v", bit, err)
		}
	}
}

func TestFullBlobKZG(t *testing.T) {
	v, err := jsonfile.Read[struct{ VersionedHash, Digest common.Hash }]("../spec/testvectors/da/blob-position.json")
	if err != nil {
		t.Fatal(err)
	}
	var blob kzg4844.Blob
	blob[3*params.BlobTxBytesPerFieldElement+31] = 7
	h, err := BlobHashes([]kzg4844.Blob{blob})
	if err != nil || h[0] != v.VersionedHash || crypto.Keccak256Hash(blob[:]) != v.Digest {
		t.Fatal("full Blob differs from independent vector", err)
	}
	blob[len(blob)-1] = 1
	if _, err := blobHashes([]kzg4844.Blob{blob}, h); err == nil {
		t.Fatal("accepted a modified Blob tail")
	}
}

func TestPackedSettlementBlobs(t *testing.T) {
	vector, err := jsonfile.Read[struct {
		Manifest, Stream, PublicValues hexutil.Bytes
		HistoryCheckpoint              checkpoint.Registration
		RegisteredHistoryVersion       protocol.HistoryVersion
		BatchID                        common.Hash
		BlobVersionedHashes            []common.Hash
		SettlementClaims
	}]("../spec/testvectors/da/accepted-range.json")
	if err != nil {
		t.Fatal(err)
	}
	// Bind the registered first range to the accepted public values, then
	// reconstruct the carrier and the position-specific KZG hashes.
	m, err := DecodeManifest(vector.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := m.ID()
	if err != nil || batch != vector.BatchID || len(vector.PublicValues) != 896 ||
		common.Hash(vector.PublicValues[128:160]) != vector.BatchCommitment || uint64(len(vector.Stream)) != m.EncodedLength {
		t.Fatal("registered bytes differ from the accepted batch", batch, err)
	}
	// Journal word eight opens the exact Registry checkpoint, independently
	// of both the L2 network in word one and the program hash in word three.
	if id, err := vector.HistoryCheckpoint.ID(); err != nil || id != common.Hash(vector.PublicValues[224:256]) ||
		vector.RegisteredHistoryVersion != vector.HistoryCheckpoint.HistoryVersion {
		t.Fatal("registered checkpoint differs from the accepted journal", id, err)
	}
	blobs, err := Pack(vector.Stream)
	if err != nil {
		t.Fatal(err)
	}
	parent := protocol.Head{ConsensusRoot: common.Hash(vector.PublicValues[320:352])}
	opening, err := testda.PublishedOpening(t.Context(), parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := opening.Verify(m.NetworkInstanceID, parent.ConsensusRoot); err != nil {
		t.Fatal("invalid parent Published opening", err)
	}
	records, err := RecoverIndexedBatch(m, blobs, vector.BlobVersionedHashes, v1Schedule, opening.ParentPublishedAnchorRoot)
	if err != nil || len(records) != 2 || m.StartHeight != 1 || m.EndHeight != 2 {
		t.Fatal("first range replay did not recover H1–H2", len(records), err)
	}
	claims, err := (SettledManifests{m}).Claims(v1Schedule)
	if err != nil || claims != vector.SettlementClaims || common.Hash(vector.PublicValues[160:192]) != claims.ReplayCommitment || common.Hash(vector.PublicValues[192:224]) != claims.RangePublicationCommitment {
		t.Fatal("invalid settlement claims", claims, err)
	}
}

// Maximum canonical acceptRange envelope for the development verifier. The Solidity
// ABI and the full nonzero Accepted storage write set are checked in L1Settlement.t.sol.
func TestMaximumDevelopmentSettlementGasComponents(t *testing.T) {
	// Selector, three head words, fourteen Claim words, a 64-ID array and the proof.
	const calldataBytes = 2692
	// Treat every ABI byte as nonzero to bound both zero/nonzero charging regimes.
	data := bytes.Repeat([]byte{0xff}, calldataBytes)
	from, to := common.Address{1}, common.Address{2}
	rules := params.Rules{IsIstanbul: true, IsOsaka: true, IsAmsterdam: true}
	intrinsic, err := core.IntrinsicGas(data, nil, nil, from, &to, common.U2560, rules)
	if err != nil || intrinsic != 58072 {
		t.Fatalf("intrinsic gas %d: %v", intrinsic, err)
	}
	floor, err := core.FloorDataGas(rules, from, &to, common.U2560, data, nil)
	if err != nil || floor != 187288 {
		t.Fatalf("calldata floor %d: %v", floor, err)
	}
	const newSlots = 13 // 12 Accepted words and the first latestAcceptedHeight.
	if gas := newSlots * params.StorageCreationSize * params.CostPerStateByte; gas != 1272960 {
		t.Fatalf("maximum new storage cost %d", gas)
	}
}
