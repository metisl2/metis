package da

import (
	"bytes"
	"encoding/binary"
	"errors"
	"maps"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

const dictionaryCountBytes = 4
const dictionaryEntryHeaderBytes = 2 + common.HashLength + 4
const emptyCarrierOverhead = segmentStreamExtentBytes + dictionaryCountBytes

// PublicKeyDictionary contains the authenticated public-key openings for all
// NORMAL reveals in this Batch, including business rejections.
type PublicKeyDictionary map[protocol.Hash]protocol.SigningKey

// additions checks the current record before reserving any space in the Batch.
// The caller selects enrollment under the scheduled Open and commits the
// entries only if the replay record also fits.
func (d PublicKeyDictionary) additions(r *protocol.Record, replay *protocol.ReplayRecord, enrollment protocol.SignaturePolicy) (PublicKeyDictionary, int, error) {
	if protocol.CommitResult(replay.Header.Kind) != protocol.Normal {
		return nil, 0, nil
	}
	obligations, err := replay.KeyRevealAuthStatements()
	if err != nil {
		return nil, 0, err
	}
	if len(obligations) != len(r.KeyRevealWitnesses) {
		return nil, 0, errors.Join(protocol.ErrPublicKeyUnavailable, errors.New("incomplete NORMAL public key openings"))
	}
	var added PublicKeyDictionary
	size := 0
	for i, obligation := range obligations {
		ref := obligation.Context.KeyID
		key := protocol.SigningKey{Algorithm: obligation.Algorithm, PublicKey: r.KeyRevealWitnesses[i].PublicKey}
		if !enrollment.Allows(key.Algorithm) {
			return nil, 0, errors.New("public key algorithm outside enrollment policy")
		}
		prior, ok := d[ref]
		if !ok {
			prior, ok = added[ref]
		}
		if ok {
			if !prior.Equal(key) {
				return nil, 0, errors.New("conflicting public key openings")
			}
			continue
		}
		if err := protocol.ValidatePublicKeyPreimage(protocol.NetworkInstanceID(replay.BuildContext().NetworkInstanceID), key.Algorithm, ref, key.PublicKey); err != nil {
			return nil, 0, err
		}
		if added == nil {
			added = make(PublicKeyDictionary)
		}
		added[ref] = key
		size += dictionaryEntryHeaderBytes + len(key.PublicKey)
	}
	return added, size, nil
}

func (d PublicKeyDictionary) appendTo(stream []byte) []byte {
	stream = binary.LittleEndian.AppendUint32(stream, uint32(len(d))) // #nosec G115 -- each entry is charged to the Batch budget.
	for _, id := range slices.SortedFunc(maps.Keys(d), func(a, b protocol.Hash) int { return bytes.Compare(a[:], b[:]) }) {
		key := d[id]
		stream = binary.LittleEndian.AppendUint16(stream, key.Algorithm)
		stream = append(stream, id[:]...)
		stream = binary.LittleEndian.AppendUint32(stream, uint32(len(key.PublicKey))) // #nosec G115 -- validated protocol public key.
		stream = append(stream, key.PublicKey...)
	}
	return stream
}

func decodeDictionary(raw []byte) (PublicKeyDictionary, error) {
	if len(raw) < dictionaryCountBytes {
		return nil, errors.New("missing public key dictionary")
	}
	count := binary.LittleEndian.Uint32(raw)
	raw = raw[dictionaryCountBytes:]
	if uint64(count) > uint64(len(raw)/dictionaryEntryHeaderBytes) {
		return nil, errors.New("invalid public key dictionary count")
	}
	keys := make(PublicKeyDictionary)
	var previous protocol.Hash
	for i := range count {
		if len(raw) < dictionaryEntryHeaderBytes {
			return nil, errors.New("short public key dictionary entry")
		}
		alg := binary.LittleEndian.Uint16(raw)
		id := protocol.Hash(raw[2 : 2+common.HashLength])
		n := binary.LittleEndian.Uint32(raw[2+common.HashLength:])
		raw = raw[dictionaryEntryHeaderBytes:]
		if n == 0 || int64(n) != int64(protocol.PublicKeySize(alg)) || n > protocol.MaxKeyPublicBytes || uint64(n) > uint64(len(raw)) || i != 0 && bytes.Compare(previous[:], id[:]) >= 0 {
			return nil, errors.New("invalid public key dictionary entry")
		}
		keys[id] = protocol.SigningKey{Algorithm: alg, PublicKey: raw[:n]}
		raw = raw[n:]
		previous = id
	}
	if len(raw) != 0 {
		return nil, errors.New("trailing public key dictionary bytes")
	}
	return keys, nil
}

func (keys PublicKeyDictionary) checkRecord(record *protocol.ReplayRecord, seen map[protocol.Hash]bool, enrollment protocol.SignaturePolicy) error {
	if protocol.CommitResult(record.Header.Kind) != protocol.Normal {
		return nil
	}

	obligations, err := record.KeyRevealAuthStatements()
	if err != nil {
		return err
	}
	for _, o := range obligations {
		id := o.Context.KeyID
		key, ok := keys[id]
		if !ok || key.Algorithm != o.Algorithm || !enrollment.Allows(o.Algorithm) {
			return errors.New("missing or ineligible dictionary key")
		}
		if !seen[id] {
			if err := protocol.ValidatePublicKeyPreimage(protocol.NetworkInstanceID(record.BuildContext().NetworkInstanceID), key.Algorithm, id, key.PublicKey); err != nil {
				return err
			}
			seen[id] = true
		}
	}

	return nil
}
