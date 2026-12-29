package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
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
	return ReadReplayBundleWithHistory(root, height, "")
}

// ReadReplayBundleWithHistory uses a separate Witness source when supplied.
func ReadReplayBundleWithHistory(root *os.Root, height uint64, history string) (ReplayBundle, error) {
	var bundle ReplayBundle
	name := strconv.FormatUint(height, 10)
	var err error
	if bundle.Record, err = root.ReadFile(name + ".ssz"); err != nil {
		return ReplayBundle{}, err
	}
	if bundle.Witness, err = root.ReadFile(name + ".witness.rlp"); err != nil {
		return ReplayBundle{}, err
	}
	if history != "" {
		bundle.Source, err = os.ReadFile(filepath.Join(history, name+".history.json")) // #nosec G304 -- the caller selects the archive.
	} else {
		bundle.Source, err = root.ReadFile(name + ".history.json")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return ReplayBundle{}, err
	}
	if err == nil && len(bundle.Source) == 0 {
		return ReplayBundle{}, errors.New("empty source history")
	}
	return bundle, nil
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
func ReadConflictEvidence(db ethdb.KeyValueReader) ([]byte, error) {
	return db.Get([]byte(conflictEvidenceKey))
}
func StoreConflictEvidence(db ethdb.KeyValueStore, raw []byte) error {
	return putSynced(db, []byte(conflictEvidenceKey), raw)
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

// InvalidCandidateKey outlives both execution witnesses and signature retention.
func InvalidCandidateKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("invalid-candidate/"), h)
}

const MissingCandidatePrefix = "missing-candidate/"

func MissingCandidateKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(MissingCandidatePrefix), h)
}

// LastMissingCandidate finds the last public-only penalty in [from, through].
// The reverse seek includes through, even if later heights are already staged.
func LastMissingCandidate(db ethdb.ReverseIteratee, from, through uint64) (uint64, bool, error) {
	rows := db.NewReverseIterator([]byte(MissingCandidatePrefix), binary.BigEndian.AppendUint64(nil, through))
	defer rows.Release()
	if !rows.Next() {
		return 0, false, rows.Error()
	}
	key := rows.Key()
	if len(key) != len(MissingCandidatePrefix)+8 {
		return 0, false, fmt.Errorf("invalid height key for %s", MissingCandidatePrefix)
	}
	h := binary.BigEndian.Uint64(key[len(MissingCandidatePrefix):])
	if h < from {
		return 0, false, nil
	}
	return h, true, nil
}

// CheckPublicPenalties visits installed heights whose private candidate is absent.
func CheckPublicPenalties(db ethdb.Iteratee, from, through uint64, check func(uint64) error) error {
	return checkHeightKeys(db, MissingCandidatePrefix, from, through, check)
}

func ReplayKey(h uint64) []byte { return binary.BigEndian.AppendUint64([]byte("replay/"), h) }

const authenticatedReplayPrefix = "accepted-replay/"

func AuthenticatedReplayKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(authenticatedReplayPrefix), h)
}

// CheckAcceptedReplays visits the offline dependencies in a prefix. A signer
// retirement can skip individual duties but cannot vouch for those rows.
func CheckAcceptedReplays(db ethdb.Iteratee, from, through uint64, check func(uint64) error) error {
	return checkHeightKeys(db, authenticatedReplayPrefix, from, through, check)
}

func checkHeightKeys(db ethdb.Iteratee, prefix string, from, through uint64, check func(uint64) error) error {
	rows := db.NewIterator([]byte(prefix), binary.BigEndian.AppendUint64(nil, from))
	defer rows.Release()
	for rows.Next() {
		key := rows.Key()
		if len(key) != len(prefix)+8 {
			return fmt.Errorf("invalid height key for %s", prefix)
		}
		h := binary.BigEndian.Uint64(key[len(prefix):])
		if h > through {
			break
		}
		if err := check(h); err != nil {
			return err
		}
	}
	return rows.Error()
}

const signatureReplayPrefix = "signature-replay/"

const finalizedReplayPrefix = "finalized-replay-ref/"

func FinalizedReplayKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(finalizedReplayPrefix), h)
}
func SignatureReplayKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(signatureReplayPrefix), h)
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
	return db.Get(witnessPartKey(h, part))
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

func deleteWitnessRange(rows ethdb.Batch, from, to uint64) error {
	end := append(WitnessKey(to), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	return rows.DeleteRange(WitnessKey(from), end)
}

// ReplaceWitness removes obsolete segments and the old candidate opening.
// The caller stages any newly verified opening in the same batch.
func ReplaceWitness(rows ethdb.Batch, h uint64, raw []byte) error {
	if err := deleteWitnessRange(rows, h, h); err != nil {
		return err
	}
	return PutWitness(rows, h, raw)
}

func PruneWitnesses(db ethdb.KeyValueStore, from, to uint64, progress []byte) error {
	rows := db.NewBatch()
	defer rows.Close()
	if err := deleteWitnessRange(rows, from, to); err != nil {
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

const recordSourcePrefix = "record-source/"

func ArchiveSourceKey(h uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(recordSourcePrefix), h)
}

func ReadArchiveSource(db ethdb.KeyValueReader, h uint64) ([]byte, error) {
	_, raw, err := ReadReferencedSource(db, h)
	return raw, err
}

// ReadReferencedSource returns the actual parent/plan key alongside the
// native History. An absent height reference does not imply INHERIT.
func ReadReferencedSource(db ethdb.KeyValueReader, h uint64) ([]byte, []byte, error) {
	ref, err := readOptional(db, ArchiveSourceKey(h))
	if err != nil || ref == nil {
		return nil, nil, err
	}
	if len(ref) != len(replaySourcePrefix)+2*common.HashLength || string(ref[:len(replaySourcePrefix)]) != replaySourcePrefix {
		return nil, nil, errors.New("invalid replay source reference")
	}
	raw, err := readOptional(db, ref)
	if err != nil {
		return nil, nil, err
	}
	if raw == nil {
		return nil, nil, ErrPublishedSourceMissing
	}
	if len(raw) == 0 {
		return nil, nil, errors.New("invalid replay source length")
	}
	return ref, raw, nil
}

func NativeSnapshotKey(root common.Hash) []byte { return append([]byte("native/"), root[:]...) }
