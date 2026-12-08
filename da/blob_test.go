package da

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

func TestPack(t *testing.T) {
	for _, n := range []int{1, payloadPerElement, BlobCapacity, BlobCapacity + 1} {
		input := bytes.Repeat([]byte{0xff}, n)
		blobs, err := Pack(input)
		if err != nil {
			t.Fatal(err)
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
		blobs[0][0] = 1
		if _, err := Unpack(blobs, n); err == nil {
			t.Fatal("accepted nonzero field prefix")
		}
		blobs[0][0] = 0
		if n%BlobCapacity != 0 {
			blobs[len(blobs)-1][len(kzg4844.Blob{})-1] = 1
			if _, err := Unpack(blobs, n); err == nil {
				t.Fatal("accepted nonzero padding")
			}
		}
	}
}

func TestBlobOpening(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/da/blob-position.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Network, Settlement, Batch, VersionedHash, Digest, Z, Y common.Hash
		Index                                                   uint32
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	p := Position{protocol.NetworkInstanceID(v.Network), v.Settlement, v.Batch, v.Index}
	var blob kzg4844.Blob
	blob[3*params.BlobTxBytesPerFieldElement+31] = 7
	c, proof, y, err := p.Opening(&blob)
	if err != nil {
		t.Fatal(err)
	}
	h := kzg4844.CalcBlobHashV1(sha256.New(), &c)
	z := p.Challenge(&blob, h)
	if h != v.VersionedHash || crypto.Keccak256Hash(blob[:]) != v.Digest || common.Hash(z) != v.Z || common.Hash(y) != v.Y {
		t.Fatal("opening differs from the independent vector")
	}
	precompile := vm.PrecompiledContractsCancun[common.BytesToAddress([]byte{0x0a})]
	input := bytes.Join([][]byte{h[:], z[:], y[:], c[:], proof[:]}, nil)
	out, err := precompile.Run(input)
	want := common.BigToHash(fr.Modulus())
	count := common.BigToHash(new(big.Int).SetUint64(params.BlobTxFieldElementsPerBlob))
	if err != nil || !bytes.Equal(out, append(count[:], want[:]...)) || precompile.RequiredGas(input) != params.BlobTxPointEvaluationPrecompileGas {
		t.Fatalf("precompile: %x %v", out, err)
	}
	p.Index++
	wrong := p.Challenge(&blob, h)
	copy(input[32:64], wrong[:])
	if _, err := precompile.Run(input); err == nil {
		t.Fatal("accepted opening from another position")
	}
}

func TestSettlementOpeningABI(t *testing.T) {
	vector, err := jsonfile.Read[struct {
		OpeningABI, PointEvaluationInput hexutil.Bytes
		BlobVersionedHashes              []common.Hash
		Opening                          struct {
			Z, Y       common.Hash
			Commitment kzg4844.Commitment
			Proof      kzg4844.Proof
		}
	}]("../spec/testvectors/da/accepted-range.json")
	if err != nil {
		t.Fatal(err)
	}
	o := vector.Opening
	var args abi.Arguments
	for _, name := range []string{"bytes32", "bytes32", "bytes32", "bytes16", "bytes32", "bytes16"} {
		typ, err := abi.NewType(name, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, abi.Argument{Type: typ})
	}
	encoded, err := args.Pack(o.Z, o.Y, [32]byte(o.Commitment[:32]), [16]byte(o.Commitment[32:]),
		[32]byte(o.Proof[:32]), [16]byte(o.Proof[32:]))
	if err != nil || !bytes.Equal(encoded, vector.OpeningABI) {
		t.Fatalf("opening ABI differs from vector: %v", err)
	}
	hash := kzg4844.CalcBlobHashV1(sha256.New(), &o.Commitment)
	input := bytes.Join([][]byte{hash[:], o.Z[:], o.Y[:], o.Commitment[:], o.Proof[:]}, nil)
	if hash != vector.BlobVersionedHashes[0] || !bytes.Equal(input, vector.PointEvaluationInput) {
		t.Fatal("point evaluation input differs from vector")
	}
	precompile := vm.PrecompiledContractsCancun[common.BytesToAddress([]byte{0x0a})]
	if _, err := precompile.Run(input); err != nil {
		t.Fatal(err)
	}
}

// Maximum canonical acceptRange envelope for the development verifier. The Solidity
// ABI and the full nonzero Accepted storage write set are checked in L1Settlement.t.sol.
func TestMaximumDevelopmentSettlementGasComponents(t *testing.T) {
	const calldataBytes = 30724
	// Treat every ABI byte as nonzero to bound both zero/nonzero charging regimes.
	data := bytes.Repeat([]byte{0xff}, calldataBytes)
	from, to := common.Address{1}, common.Address{2}
	for _, tc := range []struct {
		name             string
		amsterdam        bool
		intrinsic, floor uint64
	}{
		{"Osaka", false, 512584, 1249960},
		{"Amsterdam", true, 506584, 1981336},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := params.Rules{IsIstanbul: true, IsOsaka: true, IsAmsterdam: tc.amsterdam}
			intrinsic, err := core.IntrinsicGas(data, nil, nil, from, &to, common.U2560, rules)
			if err != nil || intrinsic != tc.intrinsic {
				t.Fatalf("intrinsic gas %d: %v", intrinsic, err)
			}
			floor, err := core.FloorDataGas(rules, from, &to, common.U2560, data, nil)
			if err != nil || floor != tc.floor {
				t.Fatalf("calldata floor %d: %v", floor, err)
			}
		})
	}
	kzg := vm.PrecompiledContractsCancun[common.BytesToAddress([]byte{0x0a})]
	if gas := MaxBatchBlobs * kzg.RequiredGas(nil); gas != 6650000 {
		t.Fatalf("maximum KZG calls cost %d", gas)
	}
	const newSlots = 13 // 12 Accepted words and the first latestAcceptedHeight.
	if gas := newSlots * params.StorageCreationSize * params.CostPerStateByte; gas != 1272960 {
		t.Fatalf("maximum new storage cost %d", gas)
	}
}
