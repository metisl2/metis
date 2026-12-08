package da

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

// H13's unsigned candidate straddles the first blob boundary in a Raw batch.
func TestTwoBlobOpening(t *testing.T) {
	const first, last = 12, 13
	records := capacityRecords(t, first, last)
	profile, err := jsonfile.Read[struct{ BlockIDDomain common.Hash }]("../genesis/profile.json")
	if err != nil {
		t.Fatal(err)
	}
	domain := protocol.BlockIDDomain(profile.BlockIDDomain)
	base, err := replayManifest(records, common.HexToHash("0x04"), domain)
	if err != nil {
		t.Fatal(err)
	}
	var segments, all []byte
	crossHeight := 0
	for i, wire := range records {
		r, err := protocol.DecodeRecord(wire)
		if err != nil {
			t.Fatal(err)
		}
		inputs, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		unsigned, err := protocol.MarshalSSZ(&inputs)
		if err != nil {
			t.Fatal(err)
		}
		start := 4 + len(segments) + segmentHeaderSize + 4
		if start < BlobCapacity && start+len(unsigned) > BlobCapacity {
			crossHeight = first + i
		}
		segments = appendRecordSegment(segments, unsigned)
		all = binary.LittleEndian.AppendUint32(all, uint32(len(unsigned)))
		all = append(all, unsigned...)
	}
	manifest, blobs, err := packManifest(base, segments, records)
	if err != nil || len(blobs) != 2 || crossHeight != last {
		t.Fatalf("expected H%d to cross the blob boundary: %d, %d, %v", last, crossHeight, len(blobs), err)
	}
	id, err := manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	pos := Position{Network: protocol.NetworkInstanceID(manifest.NetworkInstanceID), Settlement: common.HexToHash("0x02"), Batch: id}
	context := bytes.Join([][]byte{pos.Network[:], pos.Settlement[:], pos.Batch[:]}, nil)
	var claims []byte
	precompile := vm.PrecompiledContractsCancun[common.BytesToAddress([]byte{0x0a})]
	for i := range blobs {
		pos.Index = uint32(i)
		c, opening, y, err := pos.Opening(&blobs[i])
		if err != nil {
			t.Fatal(err)
		}
		h := kzg4844.CalcBlobHashV1(sha256.New(), &c)
		z := pos.Challenge(&blobs[i], h)
		encoded := bytes.Join([][]byte{h[:], z[:], y[:], c[:], opening[:]}, nil)
		if _, err = precompile.Run(encoded); err != nil || precompile.RequiredGas(encoded) != params.BlobTxPointEvaluationPrecompileGas {
			t.Fatal("point evaluation", err)
		}
		wrong := pos.Challenge(&blobs[1-i], h)
		copy(encoded[32:64], wrong[:])
		if _, err = precompile.Run(encoded); err == nil {
			t.Fatal("opening accepted substituted blob")
		}
		context = append(context, h[:]...)
		claims = append(claims, z[:]...)
		claims = append(claims, y[:]...)
	}
	context = binary.BigEndian.AppendUint32(context, uint32(manifest.EncodedLength-BlobCapacity))
	public := bytes.Join([][]byte{context, claims, crypto.Keccak256(all)}, nil)
	spec, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("METIS_BLOB_PAIR_INPUT")
	for name, value := range map[string][]byte{"manifest.json": append(spec, '\n'), "blob.bin": bytes.Join([][]byte{blobs[0][:], blobs[1][:]}, nil), "public.bin": public} {
		if dir != "" {
			if err := os.WriteFile(filepath.Join(dir, name), value, 0600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(filepath.Join("../spec/testvectors/da/pair", name))
		if err != nil || !bytes.Equal(want, value) {
			t.Fatalf("changed pair %s: %v", name, err)
		}
	}
	t.Logf("encoded %d bytes, H%d crosses the boundary, precompile gas %d", manifest.EncodedLength, crossHeight, 2*params.BlobTxPointEvaluationPrecompileGas)
}

func capacityRecords(t *testing.T, first, last int) [][]byte {
	t.Helper()
	if work := os.Getenv("METIS_CAPACITY_RUN"); work != "" {
		records := make([][]byte, 0, last-first+1)
		for height := first; height <= last; height++ {
			raw, err := os.ReadFile(filepath.Join(work, "history", strconv.Itoa(height)+".ssz"))
			if err != nil {
				t.Fatal(err)
			}
			records = append(records, raw)
		}
		return records
	}
	file, err := os.Open("../spec/testvectors/settlement-capacity/history.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	entries := tar.NewReader(gz)
	records := make([][]byte, last-first+1)
	for {
		h, err := entries.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(h.Name, "history/") || !strings.HasSuffix(h.Name, ".ssz") {
			continue
		}
		height, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(h.Name), ".ssz"))
		if err != nil {
			t.Fatal(err)
		}
		if height >= first && height <= last {
			records[height-first], err = io.ReadAll(entries)
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	return records
}
