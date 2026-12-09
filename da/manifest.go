package da

import (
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
	NetworkInstanceID    common.Hash `abi:"networkInstanceId" json:"networkInstanceId"`       // Identity of the Metis network whose records are carried.
	DACodecVersion       uint32      `abi:"daCodecVersion" json:"daCodecVersion"`             // Codec version for decoding the batch stream.
	AuthListCommitment   common.Hash `abi:"authListCommitment" json:"authListCommitment"`     // Commitment to the ordered historical signature obligations.
	StartHeight          uint64      `abi:"startHeight" json:"startHeight"`                   // First consensus height in the batch, inclusive.
	EndHeight            uint64      `abi:"endHeight" json:"endHeight"`                       // Last consensus height in the batch, inclusive.
	ParentBlockID        common.Hash `abi:"parentBlockId" json:"parentBlockId"`               // Consensus BlockID at the height immediately before the batch.
	LastBlockID          common.Hash `abi:"lastBlockId" json:"lastBlockId"`                   // Consensus BlockID at the last height in the batch.
	ReplayCommitment     common.Hash `abi:"replayCommitment" json:"replayCommitment"`         // Rolling commitment to the ordered canonical unsigned replay inputs.
	EncodedLength        uint64      `abi:"encodedLength" json:"encodedLength"`               // Length of the encoded batch stream in bytes before Blob padding.
	BlobHashesCommitment common.Hash `abi:"blobHashesCommitment" json:"blobHashesCommitment"` // Keccak-256 of the ABI-encoded ordered Blob versioned hashes.
}

const DevelopmentCodecVersion = 1

// The static Manifest has ten ABI words.
const batchManifestABIBytes = 10 * common.HashLength

var (
	initDomain        = crypto.Keccak256Hash([]byte("METIS_REPLAY_INIT_V1"))
	recordDomain      = crypto.Keccak256Hash([]byte("METIS_REPLAY_RECORD_V1"))
	stepDomain        = crypto.Keccak256Hash([]byte("METIS_REPLAY_STEP_V1"))
	batchDomain       = crypto.Keccak256Hash([]byte("METIS_BATCH_V1"))
	manifestArguments = func() abi.Arguments {
		fields := []abi.ArgumentMarshaling{
			{Name: "networkInstanceId", Type: "bytes32"},
			{Name: "daCodecVersion", Type: "uint32"}, {Name: "authListCommitment", Type: "bytes32"}, {Name: "startHeight", Type: "uint64"}, {Name: "endHeight", Type: "uint64"},
			{Name: "parentBlockId", Type: "bytes32"}, {Name: "lastBlockId", Type: "bytes32"}, {Name: "replayCommitment", Type: "bytes32"},
			{Name: "encodedLength", Type: "uint64"}, {Name: "blobHashesCommitment", Type: "bytes32"},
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

var publicationDomain = crypto.Keccak256Hash([]byte("METIS_PUBLICATION_V1"))

var publicationIDArgs = func() abi.Arguments {
	var args abi.Arguments
	for _, name := range []string{"bytes32", "bytes32", "bytes32", "uint32", "bytes32[]"} {
		t, err := abi.NewType(name, "", nil)
		if err != nil {
			panic(err)
		}
		args = append(args, abi.Argument{Type: t})
	}
	return args
}()

// PublicationID binds the actual carrier hashes to a batch offset and settlement instance.
func PublicationID(instance, batch common.Hash, offset uint32, hashes []common.Hash) (common.Hash, error) {
	raw, err := publicationIDArgs.Pack(publicationDomain, instance, batch, offset, hashes)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(raw), nil
}

func (m BatchManifest) ID() (common.Hash, error) {
	data, err := manifestArguments.Pack(batchDomain, m)
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(data), nil
}

// BuildBatch seals installed records in independent NONE segments. The caller supplies
// the authenticated source profile's BlockID domain.
func BuildBatch(records [][]byte, domain protocol.BlockIDDomain) (BatchManifest, []kzg4844.Blob, error) {
	m, err := replayManifest(records, domain, nil)
	if err != nil {
		return BatchManifest{}, nil, err
	}
	var stream []byte
	for _, raw := range records {
		if len(stream)+singleRecordPrefix+segmentStreamExtentBytes >= MaxBatchBytes {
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
		if len(stream)+singleRecordPrefix+segmentStreamExtentBytes+len(encoded) > MaxBatchBytes {
			return BatchManifest{}, nil, errors.New("batch exceeds encoded size limit")
		}
		stream = appendRecordSegment(stream, encoded)
	}
	m, blobs, _, err := packManifest(m, stream)
	return m, blobs, err
}

func replayManifest(records [][]byte, domain protocol.BlockIDDomain, schedule ProfilesAt) (BatchManifest, error) {
	return summarizeReplay(len(records), func(i int) (protocol.ReplayRecord, error) {
		r, err := protocol.DecodeRecord(records[i])
		if err != nil {
			return protocol.ReplayRecord{}, err
		}
		return r.ReplayInputs()
	}, domain, schedule)
}

// VerifyReplayCommitments checks that unsigned records match the Manifest's
// history. It verifies canonical replay commitments, with historical roles and
// state transitions authenticated by the caller.
func (m BatchManifest) VerifyReplayCommitments(records []protocol.ReplayRecord, domain protocol.BlockIDDomain, schedule ProfilesAt) error {
	derived, err := summarizeReplay(len(records), func(i int) (protocol.ReplayRecord, error) {
		return records[i], nil
	}, domain, schedule)
	if err != nil {
		return err
	}
	return m.checkReplayCommitments(derived)
}

func summarizeReplay(count int, inputs func(int) (protocol.ReplayRecord, error), domain protocol.BlockIDDomain, schedule ProfilesAt) (BatchManifest, error) {
	if count == 0 {
		return BatchManifest{}, errors.New("empty replay batch")
	}
	var m BatchManifest
	var sourceProfile, executionProfile common.Hash
	for i := range count {
		r, err := inputs(i)
		if err != nil {
			return BatchManifest{}, err
		}
		h := r.Header
		if err := schedule.verify(h.Height, &r.Open); err != nil {
			return BatchManifest{}, err
		}
		if i == 0 {
			sourceProfile, executionProfile = r.Open.ProtocolProfile, r.Open.ExecutionProfile
			span := uint64(count) - 1
			if h.Height == 0 || span > math.MaxUint64-h.Height {
				return BatchManifest{}, errors.New("invalid batch height range")
			}
			m = BatchManifest{
				NetworkInstanceID: h.NetworkID,
				DACodecVersion:    DevelopmentCodecVersion, StartHeight: h.Height, EndHeight: h.Height + span,
				ParentBlockID: h.ParentID, LastBlockID: h.ParentID,
			}
			m.AuthListCommitment = protocol.InitialAuthListCommitment(m.NetworkInstanceID, sourceProfile, m.StartHeight, m.EndHeight, m.ParentBlockID)
			m.ReplayCommitment = crypto.Keccak256Hash(initDomain[:], h.NetworkID[:], binary.BigEndian.AppendUint64(nil, m.StartHeight), binary.BigEndian.AppendUint64(nil, m.EndHeight), h.ParentID[:])
		}
		if err := m.appendReplayRecord(&r, m.StartHeight+uint64(i), sourceProfile, executionProfile, domain); err != nil {
			return BatchManifest{}, err
		}
	}
	return m, nil
}

func (m BatchManifest) checkReplayCommitments(derived BatchManifest) error {
	if derived.AuthListCommitment != m.AuthListCommitment || derived.NetworkInstanceID != m.NetworkInstanceID ||
		derived.StartHeight != m.StartHeight || derived.EndHeight != m.EndHeight ||
		derived.ParentBlockID != m.ParentBlockID || derived.LastBlockID != m.LastBlockID ||
		derived.ReplayCommitment != m.ReplayCommitment {
		return errors.New("manifest differs from recovered history")
	}
	return nil
}

func packManifest(m BatchManifest, segments []byte) (BatchManifest, []kzg4844.Blob, []common.Hash, error) {
	stream, err := frameProvenSegments(segments)
	if err != nil {
		return BatchManifest{}, nil, nil, err
	}
	blobs, err := Pack(stream)
	if err != nil {
		return BatchManifest{}, nil, nil, err
	}
	hashes, err := BlobHashes(blobs)
	if err != nil {
		return BatchManifest{}, nil, nil, err
	}
	m.EncodedLength = uint64(len(stream))
	m.BlobHashesCommitment = BlobHashCommitment(hashes)
	return m, blobs, hashes, nil
}

// BlobHashCommitment hashes the canonical ABI encoding of a single bytes32[].
func BlobHashCommitment(hashes []common.Hash) common.Hash {
	raw := make([]byte, 2*common.HashLength, (2+len(hashes))*common.HashLength)
	raw[common.HashLength-1] = common.HashLength
	binary.BigEndian.PutUint64(raw[len(raw)-8:], uint64(len(hashes)))
	for _, hash := range hashes {
		raw = append(raw, hash[:]...)
	}
	return crypto.Keccak256Hash(raw)
}

// BlobCount checks the encoded extent before a caller allocates carrier storage.
func (m BatchManifest) BlobCount() int {
	if m.EncodedLength == 0 || m.EncodedLength > MaxBatchBytes {
		return 0
	}
	return int(1 + (m.EncodedLength-1)/BlobCapacity)
}

func (m BatchManifest) VerifyBlobHashes(hashes []common.Hash) error {
	if len(hashes) == 0 || len(hashes) != m.BlobCount() {
		return errors.New("blob hash count differs from manifest")
	}
	for _, hash := range hashes {
		if hash[0] != 1 {
			return errors.New("invalid KZG versioned hash")
		}
	}
	if BlobHashCommitment(hashes) != m.BlobHashesCommitment {
		return errors.New("ordered blob hashes differ from manifest")
	}
	return nil
}

func BlobHashes(blobs []kzg4844.Blob) ([]common.Hash, error) {
	return blobHashes(blobs, nil)
}

func blobHashes(blobs []kzg4844.Blob, expected []common.Hash) ([]common.Hash, error) {
	hashes := make([]common.Hash, len(blobs))
	sha := sha256.New()
	for i := range blobs {
		commitment, err := kzg4844.BlobToCommitment(&blobs[i])
		if err != nil {
			return nil, errors.Join(BlobMismatch(i), err)
		}
		hashes[i] = kzg4844.CalcBlobHashV1(sha, &commitment)
		if expected != nil && hashes[i] != expected[i] {
			return nil, BlobMismatch(i)
		}
	}
	return hashes, nil
}

// appendReplayRecord advances both commitments after validating the next canonical record.
func (m *BatchManifest) appendReplayRecord(r *protocol.ReplayRecord, height uint64, sourceProfile, executionProfile common.Hash, domain protocol.BlockIDDomain) error {
	h := r.Header
	if h.Height != height || h.ParentID != m.LastBlockID || h.NetworkID != m.NetworkInstanceID || r.Open.ProtocolProfile != sourceProfile {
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
	m.AuthListCommitment, err = r.AppendAuthHeight(m.AuthListCommitment, domain)
	if err != nil {
		return err
	}
	raw, err := protocol.MarshalSSZ(r)
	if err != nil {
		return err
	}
	if len(raw) > protocol.MaxRecordBytes {
		return errors.New("replay inputs exceed record size limit")
	}
	recordHash := crypto.Keccak256Hash(recordDomain[:], binary.BigEndian.AppendUint64(nil, h.Height), binary.BigEndian.AppendUint32(nil, uint32(len(raw))), raw) // #nosec G115 -- MaxRecordBytes bounds the record length.
	m.ReplayCommitment = crypto.Keccak256Hash(stepDomain[:], m.ReplayCommitment[:], recordHash[:])
	m.LastBlockID = common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root), domain))
	return nil
}

// BlobMismatch identifies a retrieved position that can be retried from another source.
type BlobMismatch int

func (i BlobMismatch) Error() string { return fmt.Sprintf("blob %d differs from manifest", int(i)) }

func validateReplayContext(r *protocol.ReplayRecord) error {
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
	body, err := protocol.HashTreeRoot(&r.Body)
	if err != nil {
		return err
	}
	if open != r.Body.OpenRoot || selection != r.Body.SelectionRoot || body != h.BodyRoot {
		return errors.New("record differs from committed Open, Selection or body")
	}
	return nil
}

// ProfilesAt returns the approved source protocol and execution profiles at a height.
type ProfilesAt func(height uint64) (protocolProfile, executionProfile common.Hash)

func (schedule ProfilesAt) verify(height uint64, open *protocol.Open) error {
	if schedule == nil {
		return nil
	}
	source, execution := schedule(height)
	if open.ProtocolProfile != source || open.ExecutionProfile != execution {
		return errors.New("record differs from historical source profiles")
	}
	return nil
}

// RecoverBatch validates all carrier positions and the complete replay history before
// returning any records. The caller authenticates the expected Manifest and parent.
func RecoverBatch(m BatchManifest, blobs []kzg4844.Blob, domain protocol.BlockIDDomain, schedule ...ProfilesAt) ([]protocol.ReplayRecord, error) {
	return recoverBatch(m, blobs, nil, domain, schedule)
}

// RecoverIndexedBatch verifies a detached Blob index and identifies which Blob
// to replace when retrieved bytes disagree with the index.
func RecoverIndexedBatch(m BatchManifest, blobs []kzg4844.Blob, expected []common.Hash, domain protocol.BlockIDDomain, schedule ...ProfilesAt) ([]protocol.ReplayRecord, error) {
	if err := m.VerifyBlobHashes(expected); err != nil {
		return nil, err
	}
	return recoverBatch(m, blobs, expected, domain, schedule)
}

func recoverBatch(m BatchManifest, blobs []kzg4844.Blob, expected []common.Hash, domain protocol.BlockIDDomain, schedule []ProfilesAt) ([]protocol.ReplayRecord, error) {
	if m.DACodecVersion != DevelopmentCodecVersion || len(blobs) == 0 || len(blobs) != m.BlobCount() {
		return nil, errors.New("invalid manifest extent or codec")
	}
	hashes, err := blobHashes(blobs, expected)
	if err != nil {
		return nil, err
	}
	if expected == nil {
		if err := m.VerifyBlobHashes(hashes); err != nil {
			return nil, err
		}
	}
	stream, err := Unpack(blobs, int(m.EncodedLength)) // #nosec G115 -- BlobCount bounds the encoded length.
	if err != nil {
		return nil, err
	}
	records, err := DecodeProvenReplay(stream)
	if err != nil {
		return nil, err
	}
	var profiles ProfilesAt
	if len(schedule) > 0 {
		profiles = schedule[0]
	}
	if err := m.VerifyReplayCommitments(records, domain, profiles); err != nil {
		return nil, err
	}
	return records, nil
}

// ABIEncode is the canonical Manifest byte string in the first publication event.
func (m BatchManifest) ABIEncode() ([]byte, error) { return manifestArguments[1:].Pack(m) }

// DecodeManifest opens the exact canonical BatchRegistered event preimage.
func DecodeManifest(data []byte) (BatchManifest, error) {
	if len(data) != batchManifestABIBytes {
		return BatchManifest{}, errors.New("invalid ABI batch manifest length")
	}
	values, err := manifestArguments[1:].Unpack(data)
	if err != nil {
		return BatchManifest{}, err
	}
	return *abi.ConvertType(values[0], new(BatchManifest)).(*BatchManifest), nil
}
