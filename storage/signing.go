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

const (
	intentSuffix    byte = 0
	signatureSuffix byte = 1
)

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

func (s SigningSlot) Reserve(db ethdb.KeyValueStore, requestID common.Hash, body, materials []byte) (bool, error) {
	intent := binary.LittleEndian.AppendUint64(requestID.Bytes(), uint64(len(body)))
	intent = append(intent, body...)

	key := s.intentKey()
	prior, err := readOptional(db, key)
	if err != nil {
		return false, err
	}
	if prior == nil {
		return true, putSynced(db, key, append(intent, materials...))
	}
	// The fixed request ID, length and signing preimage identify the obligation.
	// Keep the first recovery material, including its original signature sidecars.
	if !bytes.HasPrefix(prior, intent) {
		return false, errors.New("conflicting durable signing intent")
	}
	return false, db.SyncKeyValue()
}

func (s SigningSlot) ReadSignature(db ethdb.KeyValueStore) (*protocol.NativeSignature, error) {
	raw, err := readOptional(db, s.signatureKey())
	if err != nil || raw == nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > protocol.MaxNativeSignatureBytes {
		return nil, errors.New("invalid stored signature length")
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
	raw, err := readOptional(db, s.intentKey())
	if err != nil || raw == nil {
		return nil, nil, err
	}
	if len(raw) < common.HashLength+8 {
		return nil, nil, errors.New("truncated signing intent")
	}
	raw = raw[common.HashLength:]
	size := binary.LittleEndian.Uint64(raw)
	if size > uint64(len(raw))-8 {
		return nil, nil, errors.New("truncated sealed object")
	}
	return raw[8 : 8+size], raw[8+size:], nil
}

// BidIntentQuotes includes reserved revisions even if signing was interrupted.
func BidIntentQuotes(db ethdb.Iteratee, height, attempt uint64) iter.Seq2[uint64, error] {
	return func(yield func(uint64, error) bool) {
		prefix := NewSigningSlot(protocol.BidSigning, height, attempt).key
		it := db.NewIterator(prefix, nil)
		defer it.Release()
		for it.Next() {
			suffix := it.Key()[len(prefix):]
			if len(suffix) != 9 {
				yield(0, errors.New("invalid bid revision key"))
				return
			}
			if suffix[8] == intentSuffix && !yield(binary.BigEndian.Uint64(suffix), nil) {
				return
			}
		}
		if err := it.Error(); err != nil {
			yield(0, err)
		}
	}
}
