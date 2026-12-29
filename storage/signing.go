package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"iter"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

var ErrInvalidStoredSignature = errors.New("invalid stored signature")

var ErrConflictingSigningIntent = errors.New("conflicting durable signing intent")

var errOrphanSignature = errors.Join(ErrConflictingSigningIntent, errors.New("signature without intent"))

const (
	intentSuffix    byte = 0
	signatureSuffix byte = 1
	unsignedSuffix  byte = 2
)

const signingParentPrefix = "signing-parent/"
const bidOpenPrefix = "bid-open/"

// BidOpen is the Sequencer's original context for every quote of an Attempt.
// A Bid commits to the AuctionID, which cannot recover the execution time.
type BidOpen struct {
	Open protocol.Open
	Plan []byte `ssz-max:"1024"`
}

func ReadBidOpen(db ethdb.KeyValueReader, height, attempt uint64) (*BidOpen, error) {
	raw, err := readOptional(db, auctionKey(bidOpenPrefix, height, attempt))
	if err != nil || raw == nil {
		return nil, err
	}
	return decodeBidOpen(raw, height, attempt)
}

func decodeBidOpen(raw []byte, height, attempt uint64) (*BidOpen, error) {
	var saved BidOpen
	if err := protocol.UnmarshalSSZ(&saved, raw); err != nil || saved.Open.Height != height || saved.Open.Attempt != attempt {
		return nil, errors.Join(ErrConflictingSigningIntent, err)
	}
	return &saved, nil
}

// BidOpens reads pending Attempts without fetching their candidate payloads.
func BidOpens(db ethdb.Iteratee, height uint64) iter.Seq2[*BidOpen, error] {
	return func(yield func(*BidOpen, error) bool) {
		prefix := binary.BigEndian.AppendUint64([]byte(bidOpenPrefix), height)
		it := db.NewIterator(prefix, nil)
		defer it.Release()
		for it.Next() {
			scope := it.Key()[len(prefix):]
			if len(scope) != 8 {
				yield(nil, ErrConflictingSigningIntent)
				return
			}
			open, err := decodeBidOpen(it.Value(), height, binary.BigEndian.Uint64(scope))
			if !yield(open, err) || err != nil {
				return
			}
		}
		if err := it.Error(); err != nil {
			yield(nil, err)
		}
	}
}

func signingParentKey(height uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(signingParentPrefix), height)
}

// CheckSigningParent compares the parent shared by all locally reserved duties at this height.
func CheckSigningParent(db ethdb.KeyValueReader, height uint64, parent common.Hash) error {
	raw, err := readOptional(db, signingParentKey(height))
	if err != nil {
		return err
	}
	if raw != nil && !bytes.Equal(raw, parent[:]) {
		return ErrConflictingSigningIntent
	}
	return nil
}

type SigningSlot struct{ key []byte }

// NewSigningSlot identifies the durable intent and response for one signing responsibility.
func NewSigningSlot(p protocol.SigningPurpose, height uint64, scope ...uint64) SigningSlot {
	key := binary.BigEndian.AppendUint64([]byte{byte(p)}, height)
	for _, part := range scope {
		key = binary.BigEndian.AppendUint64(key, part)
	}
	return SigningSlot{key: key}
}

func (s SigningSlot) intentKey() []byte    { return append(bytes.Clone(s.key), intentSuffix) }
func (s SigningSlot) signatureKey() []byte { return append(bytes.Clone(s.key), signatureSuffix) }
func (s SigningSlot) unsignedKey() []byte  { return append(bytes.Clone(s.key), unsignedSuffix) }

// ConfirmedUnsigned records a Selection that has no possible signature unless
// the journal also retains a pending remote dispatch.
func (s SigningSlot) ConfirmedUnsigned(db ethdb.KeyValueReader) (bool, error) {
	return db.Has(s.unsignedKey())
}

func (s SigningSlot) ForgetUnsigned(db ethdb.KeyValueStore) error {
	if err := db.Delete(s.unsignedKey()); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

func (s SigningSlot) Reserve(db ethdb.KeyValueStore, parent, requestID common.Hash, body, materials []byte, recordUnsigned bool, bid *BidOpen) (bool, error) {
	height := binary.BigEndian.Uint64(s.key[1:])
	if err := CheckSigningParent(db, height, parent); err != nil {
		return false, err
	}
	intent := binary.LittleEndian.AppendUint64(requestID.Bytes(), uint64(len(body)))
	intent = append(intent, body...)

	prior, err := s.readRawIntent(db)
	if err != nil {
		return false, err
	}
	var openKey, openBytes []byte
	if bid != nil {
		openKey = auctionKey(bidOpenPrefix, height, bid.Open.Attempt)
		openBytes, err = protocol.MarshalSSZ(bid)
		if err != nil {
			return false, err
		}
		saved, err := readOptional(db, openKey)
		if err != nil {
			return false, err
		}
		if (saved != nil || prior != nil) && !bytes.Equal(saved, openBytes) {
			return false, ErrConflictingSigningIntent
		}
	}
	if prior != nil {
		// The fixed request ID, length and signing preimage identify the obligation.
		// Keep the first recovery material, including its original signature sidecars.
		if !bytes.HasPrefix(prior, intent) {
			return false, ErrConflictingSigningIntent
		}
		return false, db.SyncKeyValue()
	}
	value := append(intent, materials...)
	b := db.NewBatch()
	defer b.Close()
	if err := b.Put(s.intentKey(), value); err != nil {
		return false, err
	}
	if err := b.Put(signingParentKey(height), parent[:]); err != nil {
		return false, err
	}
	if bid != nil {
		if err := b.Put(openKey, openBytes); err != nil {
			return false, err
		}
	}
	// The empty journal exists exactly when a new Open is reserved.
	// Resuming an intent must never recreate a lost total.
	if s.key[0] == byte(protocol.OpenSigning) {
		if err := stageNewBidJournal(db, b, body); err != nil {
			return false, err
		}
	}
	if recordUnsigned {
		if err := b.Put(s.unsignedKey(), []byte{}); err != nil {
			return false, err
		}
	}
	if err := b.Write(); err != nil {
		return false, err
	}
	return true, db.SyncKeyValue()
}

func (s SigningSlot) HasIntent(db ethdb.KeyValueReader) (bool, error) {
	return db.Has(s.intentKey())
}

func (s SigningSlot) HasSignature(db ethdb.KeyValueReader) (bool, error) {
	return db.Has(s.signatureKey())
}

func (s SigningSlot) ReadSignature(db ethdb.KeyValueStore) (*protocol.NativeSignature, error) {
	raw, err := readOptional(db, s.signatureKey())
	if err != nil || raw == nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > protocol.MaxNativeSignatureBytes {
		return nil, ErrInvalidStoredSignature
	}
	if err := db.SyncKeyValue(); err != nil {
		return nil, err
	}
	sig := protocol.NativeSignature(raw)
	return &sig, nil
}

func (s SigningSlot) StoreSignature(db ethdb.KeyValueStore, sig protocol.NativeSignature) error {
	return putSynced(db, s.signatureKey(), sig[:])
}

func (s SigningSlot) ReadIntent(db ethdb.KeyValueReader) (body, materials []byte, err error) {
	_, body, materials, err = s.ReadIntentWithID(db)
	return
}

// A missing intent cannot free a signed duty. Check before both recovery
// and reservation so neither path can replace the lost preimage.
func (s SigningSlot) readRawIntent(db ethdb.KeyValueReader) ([]byte, error) {
	raw, err := readOptional(db, s.intentKey())
	if err != nil || raw != nil {
		return raw, err
	}
	signed, err := s.HasSignature(db)
	if err != nil {
		return nil, err
	}
	if signed {
		return nil, errOrphanSignature
	}
	return nil, nil
}

func (s SigningSlot) ReadIntentWithID(db ethdb.KeyValueReader) (request common.Hash, body, materials []byte, err error) {
	raw, err := s.readRawIntent(db)
	if err != nil || raw == nil {
		return request, nil, nil, err
	}
	if len(raw) < common.HashLength+8 {
		return request, nil, nil, errors.Join(ErrConflictingSigningIntent, errors.New("truncated signing intent"))
	}
	copy(request[:], raw[:common.HashLength])
	raw = raw[common.HashLength:]
	size := binary.LittleEndian.Uint64(raw)
	if size > uint64(len(raw))-8 {
		return request, nil, nil, errors.Join(ErrConflictingSigningIntent, errors.New("truncated sealed object"))
	}
	return request, raw[8 : 8+size], raw[8+size:], nil
}

// OpenIntentAttempts includes safely closed rounds and unsigned reservations.
func OpenIntentAttempts(db ethdb.Iteratee, height uint64) iter.Seq2[uint64, error] {
	return signingScopes(db, NewSigningSlot(protocol.OpenSigning, height))
}

// BidIntentQuotes includes reserved revisions even if signing was interrupted.
func BidIntentQuotes(db ethdb.Iteratee, height, attempt uint64) iter.Seq2[uint64, error] {
	return signingScopes(db, NewSigningSlot(protocol.BidSigning, height, attempt))
}

// Attempts, Bid amounts and Notice rounds sort by big-endian scope, then intent
// before signature. Never skip a signature whose matching intent was lost.
func signingScopes(db ethdb.Iteratee, prefix SigningSlot) iter.Seq2[uint64, error] {
	return func(yield func(uint64, error) bool) {
		it := db.NewIterator(prefix.key, nil)
		defer it.Release()
		var reserved uint64
		var found bool
		for it.Next() {
			suffix := it.Key()[len(prefix.key):]
			if len(suffix) != 9 {
				yield(0, errors.Join(ErrConflictingSigningIntent, errors.New("invalid scoped signing key")))
				return
			}
			scope := binary.BigEndian.Uint64(suffix)
			switch suffix[8] {
			case intentSuffix:
				reserved, found = scope, true
				if !yield(scope, nil) {
					return
				}
			case signatureSuffix:
				if !found || reserved != scope {
					yield(0, errOrphanSignature)
					return
				}
			}
		}
		if err := it.Error(); err != nil {
			yield(0, err)
		}
	}
}

// Only one remote signing request may be in flight in an operator journal.
// Its record carries the slot key, request ID and any withheld response.
var pendingSigningKey = []byte("pending-remote-signing")

func PendingRemoteSigning(db ethdb.KeyValueReader) (bool, error) {
	return db.Has(pendingSigningKey)
}

func (s SigningSlot) MarkRemoteSigning(db ethdb.KeyValueStore, requestID common.Hash, withheld protocol.NativeSignature) error {
	record := append(binary.LittleEndian.AppendUint64(nil, uint64(len(s.key))), s.key...)
	record = append(record, requestID[:]...)
	return putSynced(db, pendingSigningKey, append(record, withheld...))
}

func (s SigningSlot) CompleteRemoteSigning(db ethdb.KeyValueStore, sig protocol.NativeSignature) error {
	b := db.NewBatch()
	defer b.Close()
	if len(sig) != 0 {
		if err := b.Put(s.signatureKey(), sig); err != nil {
			return err
		}
		if s.key[0] == byte(protocol.SelectionSigning) {
			if err := b.Delete(s.unsignedKey()); err != nil {
				return err
			}
		}
	}
	if err := b.Delete(pendingSigningKey); err != nil {
		return err
	}
	if err := b.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

// HasSigningResponsibility checks local duties that a historical proof cannot
// resolve. Retained bid receipts and delivery decisions also bind the signer.
func HasSigningResponsibility(db ethdb.KeyValueStore, height uint64) (bool, error) {
	prefixes := [][]byte{signingParentKey(height), attemptKey(height), preparedKey(height), authorizationPrefix(height), deliveryPrefix(height), binary.BigEndian.AppendUint64([]byte(bidOpenPrefix), height), binary.BigEndian.AppendUint64([]byte(bidReceiptPrefix), height), binary.BigEndian.AppendUint64([]byte(proposalWorkPrefix), height), binary.BigEndian.AppendUint64([]byte(bidJournalPrefix), height)}
	for _, p := range []string{circuitStartPrefix, circuitJudgmentPrefix, circuitTransmissionPrefix} {
		prefixes = append(prefixes, append([]byte(p), deliveryPrefix(height)...))
	}
	for purpose := protocol.OpenSigning; purpose <= protocol.NoticeSigning; purpose++ {
		prefixes = append(prefixes, NewSigningSlot(purpose, height).key)
	}
	for _, prefix := range prefixes {
		it := db.NewIterator(prefix, nil)
		found := it.Next()
		err := it.Error()
		it.Release()
		if found || err != nil {
			return found, err
		}
	}
	return false, nil
}

// StageRetiredDuties enumerates every height-scoped namespace in this journal.
// The caller reconciles intent scopes and delivery authorizations before committing.
func StageRetiredDuties(db ethdb.KeyValueStore, batch ethdb.Batch, r *protocol.NativeReplay, check func(protocol.SigningPurpose, []uint64, []byte, common.Hash) error, authorization func(*protocol.DeliveryAuthorization) error) error {
	h := r.Public().Header().Height
	if err := CheckSigningParent(db, h, r.Public().Header().ParentID); err != nil {
		return err
	}
	for purpose := protocol.OpenSigning; purpose <= protocol.NoticeSigning; purpose++ {
		prefix := NewSigningSlot(purpose, h).key
		err := visitRetiredRows(db, batch, prefix, func(k, v []byte) error {
			return checkRetiredSlot(db, purpose, k[len(prefix):], k, v, check)
		})
		if err != nil {
			return err
		}
	}
	if err := visitRetiredRows(db, batch, authorizationPrefix(h), func(_, v []byte) error {
		var a protocol.DeliveryAuthorization
		if err := protocol.UnmarshalSSZ(&a, v); err != nil {
			return err
		}
		return authorization(&a)
	}); err != nil {
		return err
	}
	if err := stageAuctionReceipts(db, batch, r); err != nil {
		return err
	}
	if err := stageCircuitDuties(db, batch, r.Public().Body(), r.Public().Kind()); err != nil {
		return err
	}
	for _, prefix := range [][]byte{signingParentKey(h), attemptKey(h), preparedKey(h), deliveryPrefix(h), binary.BigEndian.AppendUint64([]byte(bidOpenPrefix), h), binary.BigEndian.AppendUint64([]byte(proposalWorkPrefix), h), binary.BigEndian.AppendUint64([]byte(bidJournalPrefix), h)} {
		if err := visitRetiredRows(db, batch, prefix, nil); err != nil {
			return err
		}
	}
	return nil
}
func visitRetiredRows(db ethdb.Iteratee, batch ethdb.Batch, prefix []byte, check func([]byte, []byte) error) error {
	it := db.NewIterator(prefix, nil)
	defer it.Release()
	for it.Next() {
		if check != nil {
			if err := check(it.Key(), it.Value()); err != nil {
				return err
			}
		}
		if batch != nil {
			if err := batch.Delete(it.Key()); err != nil {
				return err
			}
		}
	}
	return it.Error()
}

// CheckJournalTip rejects a CL rollback that would strand a later duty in the
// original exclusive journal. The next auction may already have durable rows.
func CheckJournalTip(db ethdb.KeyValueStore, head uint64) error {
	if head < ^uint64(0) {
		bound, err := db.Has(signingParentKey(head + 1))
		if err != nil {
			return err
		}
		if !bound {
			active, err := HasSigningResponsibility(db, head+1)
			if err != nil {
				return err
			}
			if active {
				return errors.New("next-height signing duties lack their parent binding")
			}
		}
	}
	if head >= ^uint64(0)-1 {
		return nil
	}
	prefixes := [][]byte{[]byte(signingParentPrefix), []byte(attemptPrefix), []byte(preparedPrefix), []byte(receivedPrefix), []byte(authorizationNamespace), []byte(bidOpenPrefix), []byte(bidReceiptPrefix), []byte(proposalWorkPrefix), []byte(bidJournalPrefix)}
	for _, p := range []string{circuitStartPrefix, circuitJudgmentPrefix, circuitTransmissionPrefix} {
		prefixes = append(prefixes, []byte(p+receivedPrefix))
	}
	for purpose := protocol.OpenSigning; purpose <= protocol.NoticeSigning; purpose++ {
		prefixes = append(prefixes, []byte{byte(purpose)})
	}
	for _, p := range prefixes {
		it := db.NewIterator(p, binary.BigEndian.AppendUint64(nil, head+2))
		bad := it.Next()
		err := it.Error()
		it.Release()
		if bad || err != nil {
			return errors.Join(err, errors.New("installed history behind active signing journal"))
		}
	}
	return nil
}

func checkRetiredSlot(db ethdb.KeyValueStore, purpose protocol.SigningPurpose, suffix, k, v []byte, check func(protocol.SigningPurpose, []uint64, []byte, common.Hash) error) error {
	if len(suffix)%8 != 1 {
		return errors.New("malformed signing slot")
	}
	slot := SigningSlot{k[:len(k)-1]}
	if suffix[len(suffix)-1] != intentSuffix {
		if suffix[len(suffix)-1] != signatureSuffix && suffix[len(suffix)-1] != unsignedSuffix {
			return errors.New("unknown journal slot row")
		}
		exists, err := db.Has(slot.intentKey())
		if err != nil || !exists {
			return errors.Join(err, errors.New("orphaned signing response"))
		}
		return nil
	}
	scope := make([]uint64, len(suffix)/8)
	for i := range scope {
		scope[i] = binary.BigEndian.Uint64(suffix[8*i:])
	}
	body, _, err := slot.ReadIntent(db)
	if err != nil {
		return err
	}
	return check(purpose, scope, body, common.Hash(v[:common.HashLength]))
}

// LatestNoticeRound returns the highest reserved Notice, including one whose
// signing response is still outstanding.
func LatestNoticeRound(db ethdb.Iteratee, height uint64) (uint64, error) {
	var round uint64
	for current, err := range signingScopes(db, NewSigningSlot(protocol.NoticeSigning, height)) {
		if err != nil {
			return 0, err
		}
		round = current
	}
	return round, nil
}
