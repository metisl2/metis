package da

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// BatchManifest commits the encoded carrier and the uncompressed replay history.
type BatchManifest struct {
	NetworkInstanceID  common.Hash             `json:"networkInstanceId"`  // Identity of the Metis network whose records are carried.
	DACodecVersion     protocol.DACodecVersion `json:"daCodecVersion"`     // Codec version for decoding the batch stream.
	AuthListCommitment common.Hash             `json:"authListCommitment"` // Commitment to the ordered historical signature obligations.
	StartHeight        uint64                  `json:"startHeight"`        // First consensus height in the batch, inclusive.
	EndHeight          uint64                  `json:"endHeight"`          // Last consensus height in the batch, inclusive.
	StartExecutionTime uint64                  `json:"startExecutionTime"` // Signed execution time at the first height, including CL-only.
	EndExecutionTime   uint64                  `json:"endExecutionTime"`   // Signed execution time at the last height, including CL-only.
	ParentBlockID      common.Hash             `json:"parentBlockId"`      // Consensus BlockID at the height immediately before the batch.
	LastBlockID        common.Hash             `json:"lastBlockId"`        // Consensus BlockID at the last height in the batch.
	ReplayCommitment   common.Hash             `json:"replayCommitment"`   // Rolling commitment to the ordered canonical unsigned replay inputs.
	EncodedLength      uint64                  `json:"encodedLength"`      // Length of the encoded batch stream in bytes before Blob padding.
	BlobHashesRoot     common.Hash             `json:"blobHashesRoot"`     // Position-bound Merkle root of the ordered Blob versioned hashes.
}

const DevelopmentCodecVersion = 1

// ManifestABIBytes is the exact BatchRegistered manifest length.
// The same eight inline words are the first argument of publishDA.
const ManifestABIBytes = 8 * common.HashLength

// PackedManifest is the Solidity tuple. Keep the logical fields in BatchManifest
// for JSON, replay and validation. A static uint64[4] would occupy four words.
type PackedManifest struct {
	NetworkInstanceID  common.Hash `abi:"networkInstanceId"`
	CodecAndLength     *big.Int    `abi:"codecAndLength"`
	AuthListCommitment common.Hash `abi:"authListCommitment"`
	Range              common.Hash `abi:"range"`
	ParentBlockID      common.Hash `abi:"parentBlockId"`
	LastBlockID        common.Hash `abi:"lastBlockId"`
	ReplayCommitment   common.Hash `abi:"replayCommitment"`
	BlobHashesRoot     common.Hash `abi:"blobHashesRoot"`
}

var (
	initDomain        = crypto.Keccak256Hash([]byte("METIS_REPLAY_INIT_V1"))
	stepDomain        = crypto.Keccak256Hash([]byte("METIS_REPLAY_STEP_V1"))
	metadataDomain    = crypto.Keccak256Hash([]byte("METIS_BATCH_METADATA_V1"))
	batchDomain       = crypto.Keccak256Hash([]byte("METIS_BATCH_V2"))
	manifestArguments = func() abi.Arguments {
		tuple, err := abi.NewType("tuple", "", []abi.ArgumentMarshaling{
			{Name: "networkInstanceId", Type: "bytes32"}, {Name: "codecAndLength", Type: "uint96"},
			{Name: "authListCommitment", Type: "bytes32"}, {Name: "range", Type: "bytes32"},
			{Name: "parentBlockId", Type: "bytes32"}, {Name: "lastBlockId", Type: "bytes32"},
			{Name: "replayCommitment", Type: "bytes32"}, {Name: "blobHashesRoot", Type: "bytes32"},
		})
		if err != nil {
			panic(err)
		}
		return abi.Arguments{{Type: tuple}}
	}()
)

// Packed encodes word 1 as uint96. ABI left-pads [0,20) with zeroes,
// followed by BE32(codec) at [20,24) and BE64(length) at [24,32).
// Word 3 holds four BE64 values at offsets 0, 8, 16 and 24, in order.
func (m BatchManifest) Packed() PackedManifest {
	var codecAndLength [12]byte
	binary.BigEndian.PutUint32(codecAndLength[:4], uint32(m.DACodecVersion))
	binary.BigEndian.PutUint64(codecAndLength[4:], m.EncodedLength)
	var span common.Hash
	binary.BigEndian.PutUint64(span[:8], m.StartHeight)
	binary.BigEndian.PutUint64(span[8:16], m.EndHeight)
	binary.BigEndian.PutUint64(span[16:24], m.StartExecutionTime)
	binary.BigEndian.PutUint64(span[24:], m.EndExecutionTime)
	return PackedManifest{
		NetworkInstanceID: m.NetworkInstanceID, CodecAndLength: new(big.Int).SetBytes(codecAndLength[:]),
		AuthListCommitment: m.AuthListCommitment, Range: span,
		ParentBlockID: m.ParentBlockID, LastBlockID: m.LastBlockID,
		ReplayCommitment: m.ReplayCommitment, BlobHashesRoot: m.BlobHashesRoot,
	}
}

func (m BatchManifest) MetadataCommitment() (common.Hash, error) {
	data, err := m.ABIEncode()
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(metadataDomain[:], data[:ManifestABIBytes-common.HashLength]), nil
}

func (m BatchManifest) ID() (common.Hash, error) {
	metadata, err := m.MetadataCommitment()
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(batchDomain[:], metadata[:], m.BlobHashesRoot[:]), nil
}

// ValidExecutionTimes checks the outer times before comparing the Opens
// themselves. Every Open starts at or after its EL parent's time plus one.
// One height cannot supply two different execution times. Consecutive
// heights may have equal times across CL-only results.
func (m BatchManifest) ValidExecutionTimes() bool {
	return m.StartExecutionTime != 0 && m.StartExecutionTime <= m.EndExecutionTime &&
		(m.StartHeight != m.EndHeight || m.StartExecutionTime == m.EndExecutionTime)
}

// InitialReplayCommitment starts the record fold for the entire Batch.
// State shards continue this fold across their boundaries.
func (m BatchManifest) InitialReplayCommitment() common.Hash {
	return crypto.Keccak256Hash(initDomain[:], m.NetworkInstanceID[:], binary.BigEndian.AppendUint64(nil, m.StartHeight), binary.BigEndian.AppendUint64(nil, m.EndHeight), m.ParentBlockID[:])
}

func appendReplayHash(prior, record common.Hash) common.Hash {
	return crypto.Keccak256Hash(stepDomain[:], prior[:], record[:])
}

// BuildBatch seals installed records in independent NONE segments.
func BuildBatch(records [][]byte, schedule protocol.Schedule, published common.Hash, anchor func(common.Hash) ([]byte, error)) (BatchManifest, []kzg4844.Blob, error) {
	if len(records) == 0 || uint64(len(records)) > maxBatchHeights {
		return BatchManifest{}, nil, errors.New("invalid batch height range")
	}
	var m BatchManifest
	var previous replayLink
	var version protocol.ProtocolVersion
	keys := make(PublicKeyDictionary)
	expanded := emptyCarrierOverhead
	var stream []byte
	for i, raw := range records {
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		inputs, err := checkedBatchInputs(r, schedule)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		c := inputs.BuildContext()
		if i == 0 {
			version = c.ProtocolVersion
			span := uint64(len(records)) - 1
			if c.Height == 0 || span > math.MaxUint64-c.Height {
				return BatchManifest{}, nil, protocol.ErrHeightOverflow
			}
			m = beginReplay(c.NetworkInstanceID, version, c.Height, c.Height+span, c.Parent.BlockID, c.ExecutionTime)
		}
		if c.ProtocolVersion != version {
			return BatchManifest{}, nil, errors.New("mixed batch versions")
		}
		auth, err := compactObligations(&inputs, previous)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		added, size, err := keys.additions(r, auth.Reveals(), schedule.Rules(version).Enrollment)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		entry, anchorBytes, next := replayEntrySize(&inputs, published)
		expanded += size + entry
		if expanded > MaxBatchBytes {
			return BatchManifest{}, nil, errors.New("batch expanded byte budget exceeded")
		}
		if err := m.fold(&inputs, m.StartHeight+uint64(i), auth); err != nil {
			return BatchManifest{}, nil, err
		}
		previous, err = nextLink(&inputs, m.LastBlockID)
		if err != nil {
			return BatchManifest{}, nil, err
		}
		var rawAnchor []byte
		if anchorBytes != 0 {
			rawAnchor, err = readAnchor(c.PublicationPlan, anchor)
			if err != nil {
				return BatchManifest{}, nil, err
			}
		}
		maps.Copy(keys, added)
		stream = appendRecordSegment(stream, &inputs, rawAnchor)
		published = next
	}
	m, blobs, _, err := packManifest(m, stream, keys)
	return m, blobs, err
}

func checkedBatchInputs(r *protocol.Record, schedule protocol.Schedule) (protocol.ReplayRecord, error) {
	inputs, err := r.ReplayInputs()
	if err != nil {
		return protocol.ReplayRecord{}, err
	}
	if err := schedule.CheckProduction(inputs.BuildContext(), inputs.Attempt()); err != nil {
		return protocol.ReplayRecord{}, err
	}
	return inputs, validateReplayContext(&inputs)
}

func beginReplay(network common.Hash, version protocol.ProtocolVersion, start, end uint64, parent common.Hash, execution uint64) BatchManifest {
	m := BatchManifest{NetworkInstanceID: network, DACodecVersion: DevelopmentCodecVersion, StartHeight: start, EndHeight: end,
		ParentBlockID: parent, LastBlockID: parent, StartExecutionTime: execution}
	m.AuthListCommitment = protocol.InitialAuthListCommitment(network, version, start, end, parent)
	m.ReplayCommitment = m.InitialReplayCommitment()
	return m
}

func replayManifest(records [][]byte, schedule protocol.Schedule) (BatchManifest, error) {
	return summarizeReplay(len(records), func(i int) (protocol.ReplayRecord, error) {
		r, err := protocol.DecodeRecord(records[i])
		if err != nil {
			return protocol.ReplayRecord{}, err
		}
		return r.ReplayInputs()
	}, schedule)
}

// VerifyReplayCommitments checks that unsigned records match the Manifest's
// history. It verifies canonical replay commitments, with historical roles and
// state transitions authenticated by the caller.
func (m BatchManifest) VerifyReplayCommitments(records []protocol.ReplayRecord, schedule protocol.Schedule) error {
	derived, err := summarizeReplay(len(records), func(i int) (protocol.ReplayRecord, error) {
		return records[i], nil
	}, schedule)
	if err != nil {
		return err
	}
	return m.CheckReplayCommitments(derived)
}

// SummarizeReplayRange checks the requested range, schedule, replay context,
// candidate limits and commitments. It does not validate transport budgets,
// historical authorization, signatures or execution.
func SummarizeReplayRange(start, end uint64, load func(uint64) (protocol.ReplayRecord, error), schedule protocol.Schedule) (BatchManifest, error) {
	if start == 0 || end < start || end-start >= math.MaxInt {
		return BatchManifest{}, errors.New("invalid evidence range")
	}
	count := int(end - start + 1) // #nosec G115 -- range checked against MaxInt above.
	return summarizeReplay(count, func(i int) (protocol.ReplayRecord, error) {
		height := start + uint64(i) // #nosec G115 -- bounded range and nonnegative callback index.
		r, err := load(height)
		if err == nil && r.Header.Height != height {
			return protocol.ReplayRecord{}, fmt.Errorf("expected replay height %d, got %d", height, r.Header.Height)
		}
		return r, err
	}, schedule)
}

func summarizeReplay(count int, inputs func(int) (protocol.ReplayRecord, error), schedule protocol.Schedule) (BatchManifest, error) {
	if count == 0 {
		return BatchManifest{}, errors.New("empty replay batch")
	}
	var m BatchManifest
	var version protocol.ProtocolVersion
	var previousTime uint64
	for i := range count {
		r, err := inputs(i)
		if err != nil {
			return BatchManifest{}, err
		}
		h := r.Header
		active, err := schedule.RequireVersion(r.BuildContext().ExecutionTime)
		if err != nil {
			return BatchManifest{}, err
		}
		if i == 0 {
			version = active
			span := uint64(count) - 1
			if h.Height == 0 || span > math.MaxUint64-h.Height {
				return BatchManifest{}, errors.New("invalid batch height range")
			}
			m = beginReplay(h.NetworkInstanceID, version, h.Height, h.Height+span, h.ParentID, h.ExecutionTime)
		}
		if active != version || r.BuildContext().ProtocolVersion != active {
			return BatchManifest{}, errors.New("record differs from scheduled batch protocol version")
		}
		if i > 0 && r.BuildContext().Parent.Time != previousTime {
			return BatchManifest{}, errors.New("parent consensus time differs from previous result")
		}
		previousTime = h.Time
		if err := m.appendReplayRecord(&r, m.StartHeight+uint64(i)); err != nil {
			return BatchManifest{}, err
		}
	}
	return m, nil
}

func (m BatchManifest) CheckReplayCommitments(derived BatchManifest) error {
	if derived.AuthListCommitment != m.AuthListCommitment || derived.NetworkInstanceID != m.NetworkInstanceID ||
		derived.StartHeight != m.StartHeight || derived.EndHeight != m.EndHeight ||
		derived.StartExecutionTime != m.StartExecutionTime || derived.EndExecutionTime != m.EndExecutionTime ||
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

// MatchedBlob owns the bytes authenticated for one versioned hash. Copies
// cannot mutate the payload retained by a fallback source.
type MatchedBlob struct {
	blob kzg4844.Blob
	hash common.Hash
}

func MatchBlob(data []byte, expected common.Hash) (MatchedBlob, error) {
	var b MatchedBlob
	if len(data) != len(b.blob) {
		return b, errors.New("invalid Blob length")
	}
	copy(b.blob[:], data)
	hash, err := versionedHash(&b.blob)
	if err != nil || hash != expected {
		return MatchedBlob{}, errors.Join(ErrBlobMismatch, err)
	}
	b.hash = hash
	return b, nil
}

func versionedHash(blob *kzg4844.Blob) (common.Hash, error) {
	commitment, err := kzg4844.BlobToCommitment(blob)
	if err != nil {
		return common.Hash{}, err
	}
	return kzg4844.CalcBlobHashV1(sha256.New(), &commitment), nil
}

func BlobHashes(blobs []kzg4844.Blob) ([]common.Hash, error) {
	return blobHashes(blobs, nil)
}

func blobHashes(blobs []kzg4844.Blob, expected []common.Hash) ([]common.Hash, error) {
	hashes := make([]common.Hash, len(blobs))
	for i := range blobs {
		hash, err := versionedHash(&blobs[i])
		if err != nil {
			return nil, &BlobError{i, errors.Join(ErrBlobMismatch, err)}
		}
		hashes[i] = hash
		if expected != nil && hashes[i] != expected[i] {
			return nil, &BlobError{i, ErrBlobMismatch}
		}
	}
	return hashes, nil
}

// appendReplayRecord advances both commitments after validating the next canonical record.
func (m *BatchManifest) appendReplayRecord(r *protocol.ReplayRecord, height uint64) error {
	if err := validateReplayContext(r); err != nil {
		return err
	}
	if !validCandidateLimit(r.BuildContext().MaxCandidateBytes) {
		return errors.New("candidate byte limit outside protocol bounds")
	}
	auth, err := r.Obligations()
	if err != nil {
		return err
	}
	return m.fold(r, height, auth)
}

func (m *BatchManifest) fold(r *protocol.ReplayRecord, height uint64, auth protocol.ReplayObligations) error {
	h := r.Header
	if h.Height != height || h.ParentID != m.LastBlockID || h.NetworkInstanceID != m.NetworkInstanceID {
		return errors.New("discontinuous batch history")
	}
	m.EndExecutionTime = r.BuildContext().ExecutionTime
	var err error
	m.AuthListCommitment, err = auth.Append(m.AuthListCommitment)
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
	m.ReplayCommitment = appendReplayHash(m.ReplayCommitment, recordHash)
	m.LastBlockID = auth.BlockID()
	return nil
}

// ErrBlobMismatch applies only to retrieved bytes that fail verification.
var ErrBlobMismatch = errors.New("blob differs from Manifest")

// BlobError locates a read or verification failure in the ordered index.
type BlobError struct {
	Index int
	Err   error
}

func (e *BlobError) Error() string { return fmt.Sprintf("blob %d: %v", e.Index, e.Err) }
func (e *BlobError) Unwrap() error { return e.Err }

func validateReplayContext(r *protocol.ReplayRecord) error {
	h := r.Header
	if err := r.CheckIdentity(h.Height); err != nil {
		return err
	}
	if err := checkReplayTime(r); err != nil {
		return err
	}
	body, err := r.BodyRoot()
	if err != nil {
		return err
	}
	if body != h.BodyRoot {
		return errors.New("record differs from committed Open, Selection or body")
	}
	return nil
}

func checkReplayTime(r *protocol.ReplayRecord) error {
	o, h := r.BuildContext(), r.Header
	// ExecutionTime is at least parentEL + 1, including for the first Open
	// where the DA carrier alone cannot otherwise recover the EL parent.
	if o.ExecutionTime == 0 || o.OpenTime == math.MaxUint64 || o.OpenTime < o.Parent.Time || o.ExecutionTime < o.OpenTime || o.ExecutionTime-o.OpenTime > 1 ||
		h.ExecutionTime != o.ExecutionTime || h.Time < h.ExecutionTime || h.Time <= o.Parent.Time {
		return errors.New("record execution time differs from Open or parent")
	}
	return nil
}

// RecoverBatch validates all carrier positions and the complete replay history before
// returning any records. The caller authenticates the expected Manifest and parent.
func RecoverBatch(m BatchManifest, blobs []kzg4844.Blob, schedule protocol.Schedule, published common.Hash) ([]protocol.ReplayRecord, error) {
	records, _, err := RecoverBatchWithKeys(m, blobs, nil, schedule, published)
	return canonicalRecords(records), err
}

// RecoverIndexedBatch verifies a detached Blob index and identifies which Blob
// to replace when retrieved bytes disagree with the index.
func RecoverIndexedBatch(m BatchManifest, blobs []kzg4844.Blob, expected []common.Hash, schedule protocol.Schedule, published common.Hash) ([]protocol.ReplayRecord, error) {
	if expected == nil {
		return nil, errors.New("missing detached blob index")
	}
	records, _, err := RecoverBatchWithKeys(m, blobs, expected, schedule, published)
	return canonicalRecords(records), err
}

func RecoverBatchWithKeys(m BatchManifest, blobs []kzg4844.Blob, expected []common.Hash, schedule protocol.Schedule, published common.Hash) ([]ReplayEntry, PublicKeyDictionary, error) {
	if (SettledManifests{m}).Check() != nil || len(blobs) == 0 || len(blobs) != m.BlobCount() {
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
	return decodeBatch(m, blobs, schedule, published)
}

// RecoverLocatedBatch verifies the ordered index first. The reader can
// retry one position without rechecking the other Blob commitments.
func RecoverLocatedBatch(m BatchManifest, expected []common.Hash, schedule protocol.Schedule, published common.Hash, read func(int) (MatchedBlob, error)) ([]ReplayEntry, PublicKeyDictionary, error) {
	if err := (SettledManifests{m}).Check(); err != nil {
		return nil, nil, err
	}
	if err := m.VerifyBlobHashes(expected); err != nil {
		return nil, nil, err
	}
	blobs := make([]kzg4844.Blob, len(expected))
	for i, hash := range expected {
		b, err := read(i)
		if err != nil {
			return nil, nil, &BlobError{i, err}
		}
		if b.hash != hash {
			return nil, nil, &BlobError{i, ErrBlobMismatch}
		}
		blobs[i] = b.blob
	}
	return decodeBatch(m, blobs, schedule, published)
}

func decodeBatch(m BatchManifest, blobs []kzg4844.Blob, schedule protocol.Schedule, published common.Hash) ([]ReplayEntry, PublicKeyDictionary, error) {
	stream, err := Unpack(blobs, int(m.EncodedLength)) // #nosec G115 -- BlobCount bounds the encoded length.
	if err != nil {
		return nil, nil, err
	}
	return recoverStream(stream, schedule, published, &m)
}

// ABIEncode is the canonical Manifest byte string in the first publication event.
func (m BatchManifest) ABIEncode() ([]byte, error) { return manifestArguments.Pack(m.Packed()) }

// DecodeManifest opens the exact canonical BatchRegistered event preimage.
func DecodeManifest(data []byte) (BatchManifest, error) {
	if len(data) != ManifestABIBytes {
		return BatchManifest{}, errors.New("invalid ABI batch manifest length")
	}
	// Word 1 is uint96, so reject any set bit above bit 95 before extracting
	// the two integers. The range in word 3 has no padding or dynamic offset.
	if [20]byte(data[32:52]) != ([20]byte{}) {
		return BatchManifest{}, errors.New("noncanonical ABI codecAndLength padding")
	}
	return BatchManifest{
		NetworkInstanceID:  common.Hash(data[:32]),
		DACodecVersion:     protocol.DACodecVersion(binary.BigEndian.Uint32(data[52:56])),
		EncodedLength:      binary.BigEndian.Uint64(data[56:64]),
		AuthListCommitment: common.Hash(data[64:96]),
		StartHeight:        binary.BigEndian.Uint64(data[96:104]),
		EndHeight:          binary.BigEndian.Uint64(data[104:112]),
		StartExecutionTime: binary.BigEndian.Uint64(data[112:120]),
		EndExecutionTime:   binary.BigEndian.Uint64(data[120:128]),
		ParentBlockID:      common.Hash(data[128:160]), LastBlockID: common.Hash(data[160:192]),
		ReplayCommitment: common.Hash(data[192:224]), BlobHashesRoot: common.Hash(data[224:]),
	}, nil
}

// InstalledSignatureJournal derives a standalone journal over a locally
// authenticated range. Both endpoints are checked against the same installed view.
func InstalledSignatureJournal(ctx context.Context, start, end uint64, proofVersion protocol.SignatureProofVersion, schedule protocol.Schedule, records interface {
	Head() protocol.Head
	BlockIDAt(uint64) (common.Hash, error)
	InstalledReplay(uint64) (protocol.ReplayRecord, error)
}) (protocol.SignaturePublicValues, error) {
	var journal protocol.SignaturePublicValues
	if start == 0 || end < start || end > records.Head().H || end-start >= math.MaxInt || proofVersion != protocol.SignatureProofV1 {
		return journal, errors.New("invalid installed signature range or proof version")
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
	}, schedule)
	if err != nil {
		return journal, err
	}
	if start != manifest.StartHeight || end != manifest.EndHeight || parent != manifest.ParentBlockID || last != manifest.LastBlockID {
		return journal, errors.New("journal differs from installed history")
	}
	source := schedule.VersionAt(manifest.StartExecutionTime)
	return protocol.SignaturePublicValues{NetworkInstanceID: manifest.NetworkInstanceID, ProtocolVersion: source, SignatureProofVersion: proofVersion, StartHeight: start, EndHeight: end, ParentBlockID: parent, LastBlockID: last, AuthListCommitment: manifest.AuthListCommitment}, nil
}

// ValidPublicationRange bounds the history walk before any local record reads.
func (m BatchManifest) ValidPublicationRange(schedule protocol.Schedule) bool {
	if (SettledManifests{m}).Check() != nil {
		return false
	}
	v, err := schedule.RequireVersion(m.StartExecutionTime)
	return err == nil && v == schedule.VersionAt(m.EndExecutionTime)
}

// MatchPublication checks only the installed history commitments. The caller
// authenticates the bitmap separately. Missing input is retryable, a mismatch
// or impossible expanded size excludes this candidate.
func (m BatchManifest) MatchPublication(ctx context.Context, schedule protocol.Schedule, published common.Hash, load func(uint64) (protocol.ReplayRecord, error)) (bool, error) {
	if !m.ValidPublicationRange(schedule) {
		return false, nil
	}
	remaining := MaxBatchBytes - emptyCarrierOverhead
	var readErr error
	derived, err := SummarizeReplayRange(m.StartHeight, m.EndHeight, func(h uint64) (protocol.ReplayRecord, error) {
		if readErr = ctx.Err(); readErr != nil {
			return protocol.ReplayRecord{}, readErr
		}
		var r protocol.ReplayRecord
		r, readErr = load(h)
		if readErr != nil {
			return r, readErr
		}
		size, err := protocol.SizeSSZ(&r)
		if err != nil {
			return r, err
		}
		update, next := r.Publication(published)
		if update {
			remaining -= genesis.AnchorSSZBytes
		}
		published = next
		remaining -= segmentRecordExtentBytes + size
		if remaining < 0 {
			return r, errors.New("publication exceeds expanded Batch limit")
		}
		return r, nil
	}, schedule)
	return err == nil && m.CheckReplayCommitments(derived) == nil, readErr
}
