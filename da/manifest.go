package da

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/protocol"
)

// BatchManifest commits the encoded carrier and the uncompressed replay history.
type BatchManifest struct {
	NetworkInstanceID       common.Hash   `abi:"networkInstanceId" json:"networkInstanceId"`
	SettlementProfileID     common.Hash   `abi:"settlementProfileId" json:"settlementProfileId"`
	SourceProtocolProfileID common.Hash   `abi:"sourceProtocolProfileId" json:"sourceProtocolProfileId"`
	DACodecVersion          uint32        `abi:"daCodecVersion" json:"daCodecVersion"`
	ReplayMode              uint8         `abi:"replayMode" json:"replayMode"`
	AuthListCommitment      common.Hash   `abi:"authListCommitment" json:"authListCommitment"`
	StartHeight             uint64        `abi:"startHeight" json:"startHeight"`
	EndHeight               uint64        `abi:"endHeight" json:"endHeight"`
	ParentBlockID           common.Hash   `abi:"parentBlockId" json:"parentBlockId"`
	LastBlockID             common.Hash   `abi:"lastBlockId" json:"lastBlockId"`
	ReplayCommitment        common.Hash   `abi:"replayCommitment" json:"replayCommitment"`
	EncodedLength           uint64        `abi:"encodedLength" json:"encodedLength"`
	BlobVersionedHashes     []common.Hash `abi:"blobVersionedHashes" json:"blobVersionedHashes"`
}

const DevelopmentCodecVersion = 1

var (
	initDomain        = crypto.Keccak256Hash([]byte("METIS_REPLAY_INIT_V1"))
	recordDomain      = crypto.Keccak256Hash([]byte("METIS_REPLAY_RECORD_V1"))
	stepDomain        = crypto.Keccak256Hash([]byte("METIS_REPLAY_STEP_V1"))
	batchDomain       = crypto.Keccak256Hash([]byte("METIS_BATCH_V1"))
	manifestArguments = func() abi.Arguments {
		fields := []abi.ArgumentMarshaling{
			{Name: "networkInstanceId", Type: "bytes32"}, {Name: "settlementProfileId", Type: "bytes32"}, {Name: "sourceProtocolProfileId", Type: "bytes32"},
			{Name: "daCodecVersion", Type: "uint32"}, {Name: "replayMode", Type: "uint8"}, {Name: "authListCommitment", Type: "bytes32"}, {Name: "startHeight", Type: "uint64"}, {Name: "endHeight", Type: "uint64"},
			{Name: "parentBlockId", Type: "bytes32"}, {Name: "lastBlockId", Type: "bytes32"}, {Name: "replayCommitment", Type: "bytes32"},
			{Name: "encodedLength", Type: "uint64"}, {Name: "blobVersionedHashes", Type: "bytes32[]"},
		}
		digest, err := abi.NewType("bytes32", "", nil)
		if err != nil {
			panic(err)
		}
		tuple, err := abi.NewType("tuple", "", fields)
		if err != nil {
			panic(err)
		}
		return abi.Arguments{{Type: digest}, {Type: tuple}}
	}()
)

func (m BatchManifest) ID() (common.Hash, error) {
	data, err := manifestArguments.Pack(batchDomain, m)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(data), nil
}

// BuildBatch seals installed records in independent NONE segments. The caller supplies
// the settlement profile and the authenticated source profile's BlockID domain.
func BuildBatch(records [][]byte, settlement common.Hash, domain protocol.BlockIDDomain) (BatchManifest, []kzg4844.Blob, error) {
	m, err := replayManifest(records, settlement, domain)
	if err != nil {
		return BatchManifest{}, nil, err
	}
	var stream []byte
	for _, raw := range records {
		if len(stream)+singleRecordPrefix+len(raw) > MaxBatchBytes {
			return BatchManifest{}, nil, errors.New("batch exceeds encoded size limit")
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		inputs, err := r.ReplayInputs()
		if err != nil {
			return BatchManifest{}, nil, err
		}
		encoded, err := protocol.MarshalSSZ(&inputs)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		stream = appendRecordSegment(stream, encoded)
	}
	return packManifest(m, stream, records)
}

func replayManifest(records [][]byte, settlement common.Hash, domain protocol.BlockIDDomain) (BatchManifest, error) {
	var m BatchManifest
	if len(records) == 0 {
		return m, errors.New("empty replay batch")
	}
	var executionProfile common.Hash
	for i, raw := range records {
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return BatchManifest{}, err
		}
		h := r.Header
		if i == 0 {
			executionProfile = r.Open.ExecutionProfile
			span := uint64(len(records)) - 1
			if h.Height == 0 || span > math.MaxUint64-h.Height {
				return BatchManifest{}, errors.New("invalid batch height range")
			}
			m = BatchManifest{
				NetworkInstanceID: h.NetworkID, SettlementProfileID: settlement, SourceProtocolProfileID: r.Open.ProtocolProfile,
				DACodecVersion: DevelopmentCodecVersion, StartHeight: h.Height, EndHeight: h.Height + span,
				ParentBlockID: h.ParentID, LastBlockID: h.ParentID,
			}
			m.ReplayMode = RawReplay
			m.AuthListCommitment = m.initialAuthCommitment()
			m.ReplayCommitment = crypto.Keccak256Hash(initDomain[:], h.NetworkID[:], binary.BigEndian.AppendUint64(nil, m.StartHeight), binary.BigEndian.AppendUint64(nil, m.EndHeight), h.ParentID[:])
		}
		if err := m.appendRecord(r, m.StartHeight+uint64(i), executionProfile, domain); err != nil {
			return BatchManifest{}, err
		}
	}
	return m, nil
}

func packManifest(m BatchManifest, segments []byte, records [][]byte) (BatchManifest, []kzg4844.Blob, error) {
	stream, err := rawFrame(m, segments, records)
	if err != nil {
		return BatchManifest{}, nil, err
	}
	blobs, err := Pack(stream)
	if err != nil {
		return BatchManifest{}, nil, err
	}
	m.EncodedLength = uint64(len(stream))
	for i := range blobs {
		c, err := kzg4844.BlobToCommitment(&blobs[i])
		if err != nil {
			return BatchManifest{}, nil, err
		}
		m.BlobVersionedHashes = append(m.BlobVersionedHashes, kzg4844.CalcBlobHashV1(sha256.New(), &c))
	}
	return m, blobs, nil
}

// appendRecord advances both commitments after validating the next canonical record.
func (m *BatchManifest) appendRecord(r *protocol.Record, height uint64, executionProfile common.Hash, domain protocol.BlockIDDomain) error {
	h := r.Header
	if h.Height != height || h.ParentID != m.LastBlockID || h.NetworkID != m.NetworkInstanceID || r.Open.ProtocolProfile != m.SourceProtocolProfileID {
		return errors.New("discontinuous batch history or profile")
	}
	if r.Open.ExecutionProfile != executionProfile {
		return errors.New("discontinuous batch execution profile")
	}
	if err := validateReplayContext(r); err != nil {
		return err
	}
	root, err := protocol.HashTreeRoot(&h)
	if err != nil {
		return err
	}
	inputs, err := r.ReplayInputs()
	if err != nil {
		return err
	}
	m.AuthListCommitment, err = appendAuthHeight(m.AuthListCommitment, &inputs, domain)
	if err != nil {
		return err
	}
	raw, err := protocol.MarshalSSZ(&inputs)
	if err != nil {
		return err
	}
	recordHash := crypto.Keccak256Hash(recordDomain[:], binary.BigEndian.AppendUint64(nil, h.Height), binary.BigEndian.AppendUint32(nil, uint32(len(raw))), raw) // #nosec G115 -- DecodeRecord enforces MaxRecordBytes.
	m.ReplayCommitment = crypto.Keccak256Hash(stepDomain[:], m.ReplayCommitment[:], recordHash[:])
	m.LastBlockID = common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root), domain))
	return nil
}

// BlobMismatch identifies a retrieved position that can be retried from another source.
type BlobMismatch int

func (i BlobMismatch) Error() string { return fmt.Sprintf("blob %d differs from manifest", int(i)) }

func validateReplayContext(r *protocol.Record) error {
	h := r.Header
	if r.Open.Height != h.Height || r.Open.Instance != h.NetworkID || r.Open.Parent.BlockID != h.ParentID {
		return errors.New("record context differs from batch header")
	}
	open, err := protocol.HashTreeRoot(&r.Open)
	if err != nil {
		return err
	}
	selection, err := r.Selection.SelectionID()
	if err != nil {
		return err
	}
	body, err := r.Body.BodyRoot()
	if err != nil {
		return err
	}
	if open != r.Body.OpenRoot || selection != r.Body.SelectionRoot || body != h.BodyRoot {
		return errors.New("record differs from committed Open, Selection or body")
	}
	return nil
}

// RecoverBatch validates all carrier positions and the complete replay history before
// returning any records. The caller authenticates the expected Manifest and parent.
func RecoverBatch(m BatchManifest, blobs []kzg4844.Blob, domain protocol.BlockIDDomain) ([][]byte, error) {
	if m.DACodecVersion != DevelopmentCodecVersion || m.EncodedLength == 0 || m.EncodedLength > MaxBatchBytes || uint64(len(blobs)) != 1+(m.EncodedLength-1)/BlobCapacity || len(blobs) != len(m.BlobVersionedHashes) {
		return nil, errors.New("invalid manifest extent or codec")
	}
	for i := range blobs {
		c, err := kzg4844.BlobToCommitment(&blobs[i])
		if err != nil || kzg4844.CalcBlobHashV1(sha256.New(), &c) != m.BlobVersionedHashes[i] {
			return nil, BlobMismatch(i)
		}
	}
	stream, err := Unpack(blobs, int(m.EncodedLength))
	if err != nil {
		return nil, err
	}
	records, err := recoverRawFrame(m, stream)
	if err != nil {
		return nil, err
	}
	got, err := replayManifest(records, m.SettlementProfileID, domain)
	if err != nil {
		return nil, err
	}
	if got.AuthListCommitment != m.AuthListCommitment || got.NetworkInstanceID != m.NetworkInstanceID || got.SourceProtocolProfileID != m.SourceProtocolProfileID || got.StartHeight != m.StartHeight || got.EndHeight != m.EndHeight || got.ParentBlockID != m.ParentBlockID || got.LastBlockID != m.LastBlockID || got.ReplayCommitment != m.ReplayCommitment {
		return nil, errors.New("manifest differs from recovered history")
	}
	return records, nil
}

// ABIEncode is the canonical Manifest byte string in the first publication event.
func (m BatchManifest) ABIEncode() ([]byte, error) { return manifestArguments[1:].Pack(m) }

// DecodeManifest opens the exact canonical BatchRegistered event preimage.
func DecodeManifest(data []byte) (BatchManifest, error) {
	values, err := manifestArguments[1:].Unpack(data)
	if err != nil {
		return BatchManifest{}, err
	}
	m := *abi.ConvertType(values[0], new(BatchManifest)).(*BatchManifest)
	encoded, err := m.ABIEncode()
	if err != nil || !bytes.Equal(encoded, data) {
		return BatchManifest{}, errors.New("noncanonical ABI batch manifest")
	}
	return m, nil
}
