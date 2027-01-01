package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"math"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

// ReplaySourceLimit is the SSZ source byte limit in ReplayBundle.
const ReplaySourceLimit = 4 << 20

// SignedReplay carries the inputs for replay on an installed parent state.
type SignedReplay struct {
	Record []byte `ssz-max:"12582912"`
	Source []byte `ssz-max:"4194304"`
}

type ReplayBundle struct {
	Record  []byte `ssz-max:"12582912"`
	Witness []byte `ssz-max:"8388608"`
	Source  []byte `ssz-max:"4194304"`
}

// TransportPart selects the bounded wire payload for an in-memory archive.
func (b ReplayBundle) TransportPart(part uint64) (ReplayBundle, WitnessIndex, error) {
	var index WitnessIndex
	if len(b.Witness) > WitnessSegmentBytes {
		index = WitnessIndex{uint64(len(b.Witness)), crypto.Keccak256Hash(b.Witness)}
	}
	if part == 0 {
		if index.Length != 0 {
			b.Witness = nil
		}
		return b, index, nil
	}
	size, err := index.SizeAt(part - 1)
	if err != nil {
		return ReplayBundle{}, index, err
	}
	start := (part - 1) * WitnessSegmentBytes
	return ReplayBundle{Witness: b.Witness[start : start+size]}, index, nil
}

// ReadReplayBundle reads the three files used by the numbered offline archive.
func ReadReplayBundle(root *os.Root, height uint64) (ReplayBundle, error) {
	return ReadReplayBundleWithHistory(root, height, root.FS())
}

// ReadReplayBundleWithHistory uses a separate Witness source when supplied.
func ReadReplayBundleWithHistory(root *os.Root, height uint64, history fs.FS) (ReplayBundle, error) {
	var bundle ReplayBundle
	name := strconv.FormatUint(height, 10)
	var err error
	if bundle.Record, err = root.ReadFile(name + ".ssz"); err != nil {
		return ReplayBundle{}, err
	}
	if bundle.Witness, err = root.ReadFile(name + ".witness.rlp"); err != nil {
		return ReplayBundle{}, err
	}
	bundle.Source, err = ReadReplayHistory(history, height)
	if err != nil {
		return ReplayBundle{}, err
	}
	return bundle, nil
}

// ReadReplayHistory distinguishes an absent optional opening from an empty one.
func ReadReplayHistory(history fs.FS, height uint64) ([]byte, error) {
	if history == nil {
		return nil, nil
	}
	raw, err := fs.ReadFile(history, strconv.FormatUint(height, 10)+".history.json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil && len(raw) == 0 {
		return nil, errors.New("empty source history")
	}
	return raw, err
}

// GenesisCommitmentsKey binds the consensus database to its approved Genesis.
const GenesisCommitmentsKey = "genesis"

const CommonHeadKey = "common-head"
const PendingExecutionRootKey = "pending-execution-root"
const PendingRecordKey = "pending"

// FirstLiveReceipt is local PBTS evidence. Distinct signed encodings have
// independent observations even when they describe the same result.
func FirstLiveReceipt(db ethdb.KeyValueStore, height uint64, signed []byte, received time.Time) (time.Time, error) {
	key := binary.BigEndian.AppendUint64([]byte("live-header-receipt/"), height)
	key = append(key, crypto.Keccak256(signed)...)
	raw, err := readOptional(db, key)
	if err != nil {
		return time.Time{}, err
	}
	if raw != nil {
		if len(raw) == 1 && raw[0] == 0 {
			return time.Time{}, nil
		}
		if len(raw) != 8 {
			return time.Time{}, errors.New("invalid live header receipt")
		}
		return time.Unix(0, int64(binary.BigEndian.Uint64(raw))), nil // #nosec G115 -- signed Unix nanoseconds round-trip
	}
	if received.IsZero() {
		// Receipt admission overflow is durable for this authenticated preimage.
		return time.Time{}, putSynced(db, key, []byte{0})
	}
	return received, putSynced(db, key, binary.BigEndian.AppendUint64(nil, uint64(received.UnixNano()))) // #nosec G115 -- signed Unix nanoseconds round-trip
}

const observedHeaderKey = "observed-next-header"
const observedAuctionKey = "observed-next-auction"

// StoreObservedAuction retains the most advanced authenticated authorization
// for the next height, including direct Opens received before their L1 witness.
func StoreObservedAuction(db ethdb.KeyValueStore, a *protocol.PublicAuction) error {
	raw, err := protocol.MarshalSSZ(a)
	if err != nil {
		return err
	}
	return putSynced(db, []byte(observedAuctionKey), raw)
}

// ReadObservedAuction rechecks the time-dependent part of an already
// authenticated observation. A restart may install a different schedule.
func ReadObservedAuction(db ethdb.KeyValueReader, schedule protocol.Schedule) (*protocol.PublicAuction, error) {
	raw, err := readOptional(db, []byte(observedAuctionKey))
	if raw == nil || err != nil {
		return nil, err
	}
	var a protocol.PublicAuction
	if err := protocol.UnmarshalSSZ(&a, raw); err != nil {
		return nil, err
	}
	if err := schedule.CheckOpen(&a.Open); err != nil {
		return nil, err
	}
	return &a, nil
}

func ClearObservedAuction(rows ethdb.Batch) error {
	return rows.Delete([]byte(observedAuctionKey))
}

const conflictEvidenceKey = "conflicting-signed-result"

func HasConflictEvidence(db ethdb.KeyValueReader) (bool, error) {
	return db.Has([]byte(conflictEvidenceKey))
}

// Keep individual writes bounded even when a conflict includes all L1
// headers and receipts since deployment. Publish the halt marker last.
const conflictPageBytes = 8 << 20

func conflictPart(i uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(conflictEvidenceKey+"/"), i)
}

func ReadConflictEvidence(db ethdb.KeyValueReader) ([]byte, error) {
	raw, err := db.Get([]byte(conflictEvidenceKey))
	if err != nil || len(raw) != 0 {
		return raw, err
	}
	for i := uint64(0); ; i++ {
		part, err := db.Get(conflictPart(i))
		if err != nil {
			return nil, err
		}
		raw = append(raw, part...)
		if len(part) < conflictPageBytes {
			return raw, nil
		}
	}
}

// An empty marker selects consecutive pages ending in a short page,
// including a zero-length terminator for an exact multiple.
func writeConflict(raw []byte, put func([]byte, []byte) error) error {
	if len(raw) > conflictPageBytes || len(raw) == 0 {
		for i := uint64(0); ; i++ {
			size := min(len(raw), conflictPageBytes)
			if err := put(conflictPart(i), raw[:size]); err != nil {
				return err
			}
			raw = raw[size:]
			if size < conflictPageBytes {
				break
			}
		}
	}
	return put([]byte(conflictEvidenceKey), raw)
}

func StoreConflictEvidence(db ethdb.KeyValueStore, raw []byte) error {
	if err := writeConflict(raw, db.Put); err != nil {
		return err
	}
	return db.SyncKeyValue()
}
func StoreObservedHeader(db ethdb.KeyValueStore, raw []byte) error {
	return putSynced(db, []byte(observedHeaderKey), raw)
}
func ReadObservedHeader(db ethdb.KeyValueReader) (*protocol.SignedHeader, error) {
	raw, err := readOptional(db, []byte(observedHeaderKey))
	if raw == nil || err != nil {
		return nil, err
	}
	var h protocol.SignedHeader
	if err := protocol.UnmarshalSSZ(&h, raw); err != nil {
		return nil, err
	}
	return &h, nil
}

const recordPrefix = "sig-sidecar/"

func SignatureSidecarKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(recordPrefix), h)
}

// FirstSignedRecord returns the first original signed record between the
// replay base and the installed head. Rows prepared ahead of head are hidden.
func FirstSignedRecord(db ethdb.Iteratee, from, through uint64) (uint64, error) {
	rows := db.NewIterator([]byte(recordPrefix), binary.BigEndian.AppendUint64(nil, from))
	defer rows.Release()
	if rows.Next() {
		key := rows.Key()
		if len(key) != len(recordPrefix)+8 {
			return 0, errors.New("invalid signed record key")
		}
		if h := binary.BigEndian.Uint64(key[len(recordPrefix):]); h <= through {
			return h, nil
		}
	}
	return 0, rows.Error()
}

func ReplayKey(h uint64) []byte { return binary.BigEndian.AppendUint64([]byte("replay/"), h) }

const authenticatedReplayPrefix = "accepted-replay/"

func AuthenticatedReplayKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(authenticatedReplayPrefix), h)
}

const signatureReplayPrefix = "signature-replay/"

const finalizedReplayPrefix = "finalized-replay-ref/"

func FinalizedReplayKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(finalizedReplayPrefix), h)
}
func SignatureReplayKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(signatureReplayPrefix), h)
}

// WalkUnsignedHeights visits every gap between native sidecars in
// (after, through]. Walking references alone would miss a height whose
// last reference was lost. Only keys are needed for the signed heights.
func WalkUnsignedHeights(ctx context.Context, db ethdb.Iteratee, after, through uint64, visit func(uint64) error) error {
	if through <= after {
		return nil
	}
	rows := db.NewIterator([]byte(recordPrefix), binary.BigEndian.AppendUint64(nil, after+1))
	defer rows.Release()
	signed := rows.Next()
	for h := after; h < through; {
		h++
		if err := ctx.Err(); err != nil {
			return err
		}
		if signed {
			key := rows.Key()
			if len(key) != len(recordPrefix)+8 {
				return errors.New("invalid signed record key")
			}
			if binary.BigEndian.Uint64(key[len(recordPrefix):]) == h {
				signed = rows.Next()
				continue
			}
		} else if err := rows.Error(); err != nil {
			return err
		}
		if err := visit(h); err != nil {
			return err
		}
	}
	return rows.Error()
}

func HasAuthenticatedReplay(db ethdb.Iteratee) (bool, error) {
	for _, prefix := range []string{authenticatedReplayPrefix, signatureReplayPrefix, finalizedReplayPrefix} {
		rows := db.NewIterator([]byte(prefix), nil)
		has := rows.Next()
		err := rows.Error()
		rows.Release()
		if has || err != nil {
			return has, err
		}
	}
	return false, nil
}

func WitnessKey(h uint64) []byte { return binary.BigEndian.AppendUint64([]byte("witness/"), h) }

// CandidateKey shares the Witness lifetime. Its one-byte suffix is distinct
// from the segment index and the eight-byte part numbers.
func CandidateKey(h uint64) []byte { return append(WitnessKey(h), 'c') }
func CommitKey(h uint64) []byte    { return binary.BigEndian.AppendUint64([]byte("commit/"), h) }

func PendingRecord(db ethdb.KeyValueReader) ([]byte, error) {
	return readOptional(db, []byte(PendingRecordKey))
}

func PrepareRecord(db ethdb.KeyValueStore, rows ethdb.Batch, record []byte, executionRoot common.Hash) error {
	if err := rows.Put([]byte(PendingExecutionRootKey), executionRoot[:]); err != nil {
		return err
	}
	if err := rows.Put([]byte(PendingRecordKey), record); err != nil {
		return err
	}
	if err := rows.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

// PublishRecord completes a pending single record or installs a snapshot.
func PublishRecord(db ethdb.KeyValueStore, rows ethdb.Batch, head protocol.Head) error {
	for _, key := range []string{observedHeaderKey, PendingExecutionRootKey, PendingRecordKey} {
		if err := rows.Delete([]byte(key)); err != nil {
			return err
		}
	}
	if err := rows.Put(CommitKey(head.H), head.BlockID[:]); err != nil {
		return err
	}
	return PublishHead(db, rows, head)
}

// PublishHead selects the new common head atomically with the caller's
// commit indices and journal cleanup. Range progress never calls it.
func PublishHead(db ethdb.KeyValueStore, rows ethdb.Batch, head protocol.Head) error {
	raw, err := protocol.MarshalSSZ(&head)
	if err != nil {
		return err
	}
	if err := ClearObservedAuction(rows); err != nil {
		return err
	}
	if err := rows.Put([]byte(CommonHeadKey), raw); err != nil {
		return err
	}
	if err := rows.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

// WitnessSegmentBytes bounds one archive row and one replay transport segment.
const WitnessSegmentBytes = 8 << 20

type WitnessIndex struct {
	Length uint64
	Hash   common.Hash
}

func (w WitnessIndex) SizeAt(segment uint64) (uint64, error) {
	if w.Length <= WitnessSegmentBytes || segment > (w.Length-1)/WitnessSegmentBytes {
		return 0, errors.New("witness segment outside index")
	}
	return min(uint64(WitnessSegmentBytes), w.Length-segment*WitnessSegmentBytes), nil
}

func witnessPartKey(h, part uint64) []byte {
	if part == 0 {
		return WitnessKey(h)
	}
	return binary.BigEndian.AppendUint64(WitnessKey(h), part)
}

// PutWitness writes the index and segments in the caller's joint-install batch.
func PutWitness(rows ethdb.Batch, h uint64, raw []byte) error {
	if len(raw) <= WitnessSegmentBytes {
		return rows.Put(WitnessKey(h), raw)
	}
	i := WitnessIndex{uint64(len(raw)), crypto.Keccak256Hash(raw)}
	index := binary.BigEndian.AppendUint64(nil, i.Length)
	if err := rows.Put(append(WitnessKey(h), 'i'), append(index, i.Hash[:]...)); err != nil {
		return err
	}
	pos := uint64(0)
	for part := range slices.Chunk(raw, WitnessSegmentBytes) {
		if err := rows.Put(witnessPartKey(h, pos), part); err != nil {
			return err
		}
		pos++
	}
	return nil
}
func ReadWitnessIndex(db ethdb.KeyValueReader, h uint64) (WitnessIndex, error) {
	raw, err := readOptional(db, append(WitnessKey(h), 'i'))
	if err != nil || raw == nil {
		return WitnessIndex{}, err
	}
	if len(raw) != 8+common.HashLength || binary.BigEndian.Uint64(raw) <= WitnessSegmentBytes {
		return WitnessIndex{}, errors.New("invalid stored witness index")
	}
	return WitnessIndex{binary.BigEndian.Uint64(raw), common.BytesToHash(raw[8:])}, nil
}
func ReadWitnessPart(db ethdb.KeyValueReader, h, part uint64) ([]byte, error) {
	return ReadRequired(db, witnessPartKey(h, part))
}

func ReadArchive(db ethdb.KeyValueReader, h uint64) (record, witness []byte, err error) {
	record, err = ReadSignedRecord(db, h)
	if err != nil {
		return nil, nil, err
	}
	witness, err = ReadWitness(context.Background(), db, h)
	return record, witness, err
}

// ReadWitness assembles and authenticates the local witness independently of the record.
func ReadWitness(ctx context.Context, db ethdb.KeyValueReader, h uint64) ([]byte, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	index, err := ReadWitnessIndex(db, h)
	if err != nil {
		return nil, err
	}
	if index.Length == 0 {
		return ReadWitnessPart(db, h, 0)
	}
	if index.Length > math.MaxInt {
		return nil, errors.New("stored witness exceeds address space")
	}
	// Grow from actual rows so a corrupt index cannot reserve its claimed size.
	witness := make([]byte, 0, WitnessSegmentBytes)
	for pos := uint64(0); uint64(len(witness)) < index.Length; pos++ {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		part, err := ReadWitnessPart(db, h, pos)
		if err != nil {
			return nil, err
		}
		want, err := index.SizeAt(pos)
		if err != nil || uint64(len(part)) != want {
			return nil, errors.New("incomplete stored witness")
		}
		witness = append(witness, part...)
	}
	if crypto.Keccak256Hash(witness) != index.Hash {
		return nil, errors.New("stored witness hash mismatch")
	}
	return witness, nil
}

const witnessPruneProgressKey = "metis/witness-prune-progress"

func ReadWitnessPruneProgress(db ethdb.KeyValueReader) ([]byte, error) {
	return readOptional(db, []byte(witnessPruneProgressKey))
}

func PruneWitnesses(db ethdb.KeyValueStore, from, to uint64, progress []byte) error {
	rows := db.NewBatch()
	defer rows.Close()
	end := append(WitnessKey(to), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	if err := rows.DeleteRange(WitnessKey(from), end); err != nil {
		return err
	}
	if progress != nil {
		if err := rows.Put([]byte(witnessPruneProgressKey), progress); err != nil {
			return err
		}
	}
	if err := rows.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

func ArchiveSourceKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("record-source/"), h)
}

func ReadArchiveSource(db ethdb.KeyValueReader, h uint64) ([]byte, error) {
	ref, err := readOptional(db, ArchiveSourceKey(h))
	if err != nil || ref == nil {
		return nil, err
	}
	return ReadRequired(db, ref)
}

// ReadCandidateOpening returns the RLP opening of the candidate a height
// executed and rejected, for its execution hash or its block size. It is nil
// for other heights and once the Witness of the height is pruned.
func ReadCandidateOpening(db ethdb.KeyValueReader, h uint64) ([]byte, error) {
	return readOptional(db, CandidateKey(h))
}

func NativeSnapshotKey(root common.Hash) []byte { return append([]byte("native/"), root[:]...) }
