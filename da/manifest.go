package da

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/protocol"
)

// BatchManifest commits the encoded carrier and the uncompressed replay history.
type BatchManifest struct {
	NetworkInstanceID  common.Hash `abi:"networkInstanceId" json:"networkInstanceId"`   // Identity of the Metis network whose records are carried.
	DACodecVersion     uint32      `abi:"daCodecVersion" json:"daCodecVersion"`         // Codec version for decoding the batch stream.
	AuthListCommitment common.Hash `abi:"authListCommitment" json:"authListCommitment"` // Commitment to the ordered historical signature obligations.
	StartHeight        uint64      `abi:"startHeight" json:"startHeight"`               // First consensus height in the batch, inclusive.
	EndHeight          uint64      `abi:"endHeight" json:"endHeight"`                   // Last consensus height in the batch, inclusive.
	ParentBlockID      common.Hash `abi:"parentBlockId" json:"parentBlockId"`           // Consensus BlockID at the height immediately before the batch.
	LastBlockID        common.Hash `abi:"lastBlockId" json:"lastBlockId"`               // Consensus BlockID at the last height in the batch.
	ReplayCommitment   common.Hash `abi:"replayCommitment" json:"replayCommitment"`     // Rolling commitment to the ordered canonical unsigned replay inputs.
	EncodedLength      uint64      `abi:"encodedLength" json:"encodedLength"`           // Length of the encoded batch stream in bytes before Blob padding.
	BlobHashesRoot     common.Hash `abi:"blobHashesRoot" json:"blobHashesRoot"`         // Position-bound Merkle root of the ordered Blob versioned hashes.
}

const DevelopmentCodecVersion = 1

// The static Manifest has ten ABI words.
const ManifestABIBytes = 10 * common.HashLength

var (
	initDomain        = crypto.Keccak256Hash([]byte("METIS_REPLAY_INIT_V1"))
	stepDomain        = crypto.Keccak256Hash([]byte("METIS_REPLAY_STEP_V1"))
	batchDomain       = crypto.Keccak256Hash([]byte("METIS_BATCH_V1"))
	manifestArguments = func() abi.Arguments {
		fields := []abi.ArgumentMarshaling{
			{Name: "networkInstanceId", Type: "bytes32"},
			{Name: "daCodecVersion", Type: "uint32"}, {Name: "authListCommitment", Type: "bytes32"}, {Name: "startHeight", Type: "uint64"}, {Name: "endHeight", Type: "uint64"},
			{Name: "parentBlockId", Type: "bytes32"}, {Name: "lastBlockId", Type: "bytes32"}, {Name: "replayCommitment", Type: "bytes32"},
			{Name: "encodedLength", Type: "uint64"}, {Name: "blobHashesRoot", Type: "bytes32"},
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
// the authenticated source profile's BlockID domain.
func BuildBatch(records [][]byte, domain protocol.BlockIDDomain) (BatchManifest, []kzg4844.Blob, error) {
	m, err := replayManifest(records, domain, nil)
	if err != nil {
		return BatchManifest{}, nil, err
	}
	keys := make(PublicKeyDictionary)
	reserved := emptyCarrierOverhead
	var stream []byte
	for _, raw := range records {
		if len(stream)+singleRecordPrefix+reserved >= MaxBatchBytes {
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
		added, size, err := keys.additions(r, &inputs)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		reserved += size
		maps.Copy(keys, added)
		encoded, err := protocol.MarshalSSZ(&inputs)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		if len(stream)+singleRecordPrefix+reserved+len(encoded) > MaxBatchBytes {
			return BatchManifest{}, nil, errors.New("batch exceeds encoded size limit")
		}
		stream = appendRecordSegment(stream, encoded)
	}
	m, blobs, _, err := packManifest(m, stream, keys)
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
	return m.CheckReplayCommitments(derived)
}

// SummarizeReplayRange folds the canonical records of one full evidence range.
func SummarizeReplayRange(start, end uint64, load func(uint64) (protocol.ReplayRecord, error), domain protocol.BlockIDDomain, schedule ProfilesAt) (BatchManifest, error) {
	if start == 0 || end < start || end-start >= math.MaxInt {
		return BatchManifest{}, errors.New("invalid evidence range")
	}
	return summarizeReplay(int(end-start+1), func(i int) (protocol.ReplayRecord, error) { return load(start + uint64(i)) }, domain, schedule) // #nosec G115 -- bounded range and nonnegative callback index.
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

func (m BatchManifest) CheckReplayCommitments(derived BatchManifest) error {
	if derived.AuthListCommitment != m.AuthListCommitment || derived.NetworkInstanceID != m.NetworkInstanceID ||
		derived.StartHeight != m.StartHeight || derived.EndHeight != m.EndHeight ||
		derived.ParentBlockID != m.ParentBlockID || derived.LastBlockID != m.LastBlockID ||
		derived.ReplayCommitment != m.ReplayCommitment {
		return errors.New("manifest differs from recovered history")
	}
	return nil
}

func packManifest(m BatchManifest, segments []byte, keys PublicKeyDictionary) (BatchManifest, []kzg4844.Blob, []common.Hash, error) {
	stream, err := frameProvenSegments(segments, keys)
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
	m.BlobHashesRoot = BlobHashRoot(hashes)
	return m, blobs, hashes, nil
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
	if BlobHashRoot(hashes) != m.BlobHashesRoot {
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
	recordHash, err := protocol.ReplayRecordHash(h.Height, raw)
	if err != nil {
		return err
	}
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
	records, _, err := RecoverBatchWithKeys(m, blobs, nil, domain, schedule...)
	return records, err
}

// RecoverIndexedBatch verifies a detached Blob index and identifies which Blob
// to replace when retrieved bytes disagree with the index.
func RecoverIndexedBatch(m BatchManifest, blobs []kzg4844.Blob, expected []common.Hash, domain protocol.BlockIDDomain, schedule ...ProfilesAt) ([]protocol.ReplayRecord, error) {
	if expected == nil {
		return nil, errors.New("missing detached blob index")
	}
	records, _, err := RecoverBatchWithKeys(m, blobs, expected, domain, schedule...)
	return records, err
}

func RecoverBatchWithKeys(m BatchManifest, blobs []kzg4844.Blob, expected []common.Hash, domain protocol.BlockIDDomain, schedule ...ProfilesAt) ([]protocol.ReplayRecord, PublicKeyDictionary, error) {
	if m.DACodecVersion != DevelopmentCodecVersion || len(blobs) == 0 || len(blobs) != m.BlobCount() {
		return nil, nil, errors.New("invalid manifest extent or codec")
	}
	if expected != nil {
		if err := m.VerifyBlobHashes(expected); err != nil {
			return nil, nil, err
		}
	}
	hashes, err := blobHashes(blobs, expected)
	if err != nil {
		return nil, nil, err
	}
	if expected == nil {
		if err := m.VerifyBlobHashes(hashes); err != nil {
			return nil, nil, err
		}
	}
	stream, err := Unpack(blobs, int(m.EncodedLength)) // #nosec G115 -- BlobCount bounds the encoded length.
	if err != nil {
		return nil, nil, err
	}
	records, keys, err := decodeProvenReplay(stream)
	if err != nil {
		return nil, nil, err
	}
	var profiles ProfilesAt
	if len(schedule) > 0 {
		profiles = schedule[0]
	}
	if err := m.VerifyReplayCommitments(records, domain, profiles); err != nil {
		return nil, nil, err
	}
	return records, keys, nil
}

// ABIEncode is the canonical Manifest byte string in the first publication event.
func (m BatchManifest) ABIEncode() ([]byte, error) { return manifestArguments[1:].Pack(m) }

// DecodeManifest opens the exact canonical BatchRegistered event preimage.
func DecodeManifest(data []byte) (BatchManifest, error) {
	if len(data) != ManifestABIBytes {
		return BatchManifest{}, errors.New("invalid ABI batch manifest length")
	}
	values, err := manifestArguments[1:].Unpack(data)
	if err != nil {
		return BatchManifest{}, err
	}
	return *abi.ConvertType(values[0], new(BatchManifest)).(*BatchManifest), nil
}

// InstalledSignatureJournal derives a standalone journal over a locally
// authenticated range. Both endpoints are checked against the same installed view.
func InstalledSignatureJournal(ctx context.Context, start, end uint64, signatureProfile common.Hash, domain protocol.BlockIDDomain, schedule ProfilesAt, records interface {
	Head() protocol.Head
	BlockIDAt(uint64) (common.Hash, error)
	InstalledReplay(uint64) (protocol.ReplayRecord, error)
}) (protocol.SignaturePublicValues, error) {
	var journal protocol.SignaturePublicValues
	if start == 0 || end < start || end > records.Head().H || end-start >= math.MaxInt || signatureProfile == (common.Hash{}) || schedule == nil {
		return journal, errors.New("invalid installed signature range or profile")
	}
	parent, err := records.BlockIDAt(start - 1)
	if err != nil {
		return journal, err
	}
	last, err := records.BlockIDAt(end)
	if err != nil {
		return journal, err
	}
	manifest, err := summarizeReplay(int(end-start+1), func(i int) (protocol.ReplayRecord, error) { // #nosec G115 -- checked above
		if err := ctx.Err(); err != nil {
			return protocol.ReplayRecord{}, err
		}
		return records.InstalledReplay(start + uint64(i)) // #nosec G115 -- index is nonnegative and bounded by end-start
	}, domain, schedule)
	if err != nil {
		return journal, err
	}
	if start != manifest.StartHeight || end != manifest.EndHeight || parent != manifest.ParentBlockID || last != manifest.LastBlockID {
		return journal, errors.New("journal differs from installed history")
	}
	source, _ := schedule(start)
	return protocol.SignaturePublicValues{NetworkInstanceID: manifest.NetworkInstanceID, SourceProfileID: source, SignatureProfileID: signatureProfile, StartHeight: start, EndHeight: end, ParentBlockID: parent, LastBlockID: last, AuthListCommitment: manifest.AuthListCommitment}, nil
}
