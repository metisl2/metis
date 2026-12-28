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

const circuitStartPrefix = "circuit-start/"
const circuitTransmissionPrefix = "circuit-transmission/"

const preparedPrefix = "prepared-delivery/"

const receivedPrefix = "received/"

func preparedKey(height uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(preparedPrefix), height)
}

func deliveryPrefix(height uint64) []byte {
	key := binary.BigEndian.AppendUint64([]byte(receivedPrefix), height)
	return append(key, byte(protocol.SelectionSigning))
}

func deliveryKey(height, round uint64) []byte {
	return binary.BigEndian.AppendUint64(deliveryPrefix(height), round)
}

func HasPreparedDelivery(db ethdb.KeyValueReader, height uint64) (bool, error) {
	return db.Has(preparedKey(height))
}

func PreparedDelivery(db ethdb.KeyValueReader, height uint64) (uint64, []byte, error) {
	saved, err := readOptional(db, preparedKey(height))
	if err != nil || saved == nil {
		return 0, nil, err
	}
	if len(saved) <= 8 {
		return 0, nil, errors.Join(ErrConflictingSigningIntent, errors.New("incomplete prepared delivery"))
	}
	return binary.LittleEndian.Uint64(saved), saved[8:], nil
}

// ReceivedDelivery returns nil input for a missing round and an empty slice for a closed empty round.
func ReceivedDelivery(db ethdb.KeyValueReader, height, round uint64) (uint64, []byte, error) {
	obs, err := readDelivery(db, deliveryKey(height, round))
	return obs.At, obs.Input, err
}

var errCircuitReceipt = errors.Join(ErrConflictingSigningIntent, errors.New("delivery receipt and circuit judgment disagree"))

// CloseCircuit commits the pair atomically. A surviving half must never
// authorize a replacement judgment, even if no receipt remains to replay.
func readDelivery(db ethdb.KeyValueReader, key []byte) (DeliveryObservation, error) {
	var obs DeliveryObservation
	saved, err := readOptional(db, key)
	if err != nil {
		return obs, err
	}
	if saved != nil {
		obs, err = decodeDelivery(saved)
		if err != nil {
			return DeliveryObservation{}, err
		}
	}
	closed, err := db.Has(append([]byte(circuitJudgmentPrefix), key...))
	if err != nil {
		return DeliveryObservation{}, err
	}
	if closed != obs.Direct {
		return DeliveryObservation{}, errCircuitReceipt
	}
	return obs, nil
}

// A prefix of a candidate must never decode as an absence judgment, even
// when delivery and closure are both legal at the same second.
const (
	candidateReceipt byte = iota + 1
	localAbsence
	circuitAbsence
	receiptHeaderBytes = 8 + 1 + 8 // observation time, kind, byte count
)

func decodeDelivery(saved []byte) (DeliveryObservation, error) {
	var obs DeliveryObservation
	if len(saved) < receiptHeaderBytes || binary.LittleEndian.Uint64(saved[9:]) != uint64(len(saved[receiptHeaderBytes:])) {
		return obs, errors.Join(ErrConflictingSigningIntent, errors.New("invalid delivery receipt length"))
	}
	kind := saved[8]
	input := saved[receiptHeaderBytes:]
	if len(input) != 0 && kind != candidateReceipt || len(input) == 0 && kind != localAbsence && kind != circuitAbsence {
		return obs, errors.Join(ErrConflictingSigningIntent, errors.New("invalid delivery receipt kind"))
	}
	obs.At, obs.Input, obs.Direct = binary.LittleEndian.Uint64(saved), input, kind == circuitAbsence
	return obs, nil
}

func StorePreparedDelivery(db ethdb.KeyValueStore, height, at uint64, input []byte) error {
	return putSynced(db, preparedKey(height), append(binary.LittleEndian.AppendUint64(nil, at), input...))
}

func StoreReceivedDelivery(db ethdb.KeyValueStore, height, round, at uint64, input []byte) error {
	key := deliveryKey(height, round)
	kind := candidateReceipt
	if len(input) == 0 {
		kind = localAbsence
	}
	prior, err := readDelivery(db, key)
	if err != nil {
		return err
	}
	if prior.Input != nil {
		if prior.Direct || prior.At != at || !bytes.Equal(prior.Input, input) {
			return errors.New("delivery judgment already committed")
		}
		return db.SyncKeyValue()
	}
	return putSynced(db, key, encodeDelivery(at, kind, input))
}

func encodeDelivery(at uint64, kind byte, input []byte) []byte {
	row := make([]byte, receiptHeaderBytes, receiptHeaderBytes+len(input))
	binary.LittleEndian.PutUint64(row, at)
	row[8] = kind
	binary.LittleEndian.PutUint64(row[9:], uint64(len(input)))
	return append(row, input...)
}

type DeliveryObservation struct {
	Round, At uint64
	Input     []byte
	Direct    bool
}

// DeliveryHistory visits receipts in ascending round order. Input is valid until
// the next iteration.
func DeliveryHistory(db ethdb.Iteratee, height uint64) iter.Seq2[DeliveryObservation, error] {
	return func(yield func(DeliveryObservation, error) bool) {
		prefix := deliveryPrefix(height)
		it := db.NewIterator(prefix, nil)
		defer it.Release()
		// Both namespaces sort by round. Consume one judgment for each
		// Direct absence, and reject any unpaired evidence at the end.
		judgments := db.NewIterator(append([]byte(circuitJudgmentPrefix), prefix...), nil)
		defer judgments.Release()
		for it.Next() {
			key := it.Key()
			if len(key) != len(prefix)+8 {
				yield(DeliveryObservation{}, errors.New("invalid delivery journal key"))
				return
			}
			obs, err := decodeDelivery(it.Value())
			obs.Round = binary.BigEndian.Uint64(key[len(prefix):])
			if err != nil {
				yield(DeliveryObservation{}, err)
				return
			}
			if obs.Direct && (!judgments.Next() || !bytes.Equal(judgments.Key()[len(circuitJudgmentPrefix):], key)) {
				if err := judgments.Error(); err != nil {
					yield(DeliveryObservation{}, err)
				} else {
					yield(DeliveryObservation{}, errCircuitReceipt)
				}
				return
			}
			if !yield(obs, nil) {
				return
			}
		}
		if err := it.Error(); err != nil {
			yield(DeliveryObservation{}, err)
		} else if judgments.Next() {
			yield(DeliveryObservation{}, errCircuitReceipt)
		} else if err := judgments.Error(); err != nil {
			yield(DeliveryObservation{}, err)
		}
	}
}

type circuitStart struct {
	Auction, Selection common.Hash
	Recovery           protocol.DeliveryRecovery
	At                 uint64
}

func BeginCircuit(db ethdb.KeyValueStore, height uint64, auction, selection common.Hash, recovery protocol.DeliveryRecovery, serviceStart uint64) (bool, error) {
	// An interrupted attempt leaves its intent durable. Another stream can
	// still supply a valid reveal, but cannot attest to the missing interval.
	attemptKey := append([]byte(circuitStartPrefix), deliveryKey(height, recovery.RecoveryRound)...)
	resumed, err := db.Has(attemptKey)
	if err != nil || resumed {
		return resumed, err
	}
	started, err := protocol.MarshalSSZ(&circuitStart{auction, selection, recovery, serviceStart})
	if err != nil {
		return false, err
	}
	return false, putSynced(db, attemptKey, started)
}

const circuitJudgmentPrefix = "circuit/"

func CloseCircuit(db ethdb.KeyValueStore, height uint64, facts *protocol.CircuitJudgment, at uint64) error {
	// Commit the supporting local observations and the empty judgment together.
	// Restart can only reuse a closed window for this exact signed responsibility.
	data, err := protocol.MarshalSSZ(facts)
	if err != nil {
		return err
	}
	key := deliveryKey(height, facts.Recovery.RecoveryRound)
	prior, err := readDelivery(db, key)
	if err != nil {
		return err
	}
	if prior.Input != nil {
		if !prior.Direct || prior.At != at {
			return errors.New("delivery judgment already committed")
		}
		return db.SyncKeyValue()
	}
	batch := db.NewBatch()
	defer batch.Close()
	if err = batch.Put(append([]byte(circuitJudgmentPrefix), key...), data); err != nil {
		return err
	}
	if err = batch.Put(key, encodeDelivery(at, circuitAbsence, nil)); err != nil {
		return err
	}
	if err = batch.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

func ReadCircuitJudgment(db ethdb.KeyValueReader, height, round uint64) (protocol.CircuitJudgment, error) {
	var facts protocol.CircuitJudgment
	raw, err := readOptional(db, append([]byte(circuitJudgmentPrefix), deliveryKey(height, round)...))
	if err != nil {
		return facts, err
	}
	if raw == nil {
		return facts, errors.Join(ErrConflictingSigningIntent, errors.New("missing circuit judgment"))
	}
	if err := protocol.UnmarshalSSZ(&facts, raw); err != nil {
		return facts, errors.Join(ErrConflictingSigningIntent, err)
	}
	return facts, nil
}

// CheckAbsence binds Direct evidence to the exact signed responsibility.
// A local empty receipt cannot bypass a retained Direct service start.
func (obs DeliveryObservation) CheckAbsence(db ethdb.KeyValueReader, auction protocol.AuctionBuild, recovery protocol.DeliveryRecovery, end uint64) error {
	key := deliveryKey(auction.Open.Height, obs.Round)
	raw, err := readOptional(db, append([]byte(circuitStartPrefix), key...))
	if err != nil {
		return err
	}
	if !obs.Direct {
		if raw != nil {
			return errors.Join(ErrConflictingSigningIntent, errors.New("local absence conflicts with Direct service"))
		}
		return nil
	}
	facts, err := ReadCircuitJudgment(db, auction.Open.Height, obs.Round)
	if err != nil {
		return err
	}
	selection, err := auction.Selection.SelectionID()
	if err != nil {
		return err
	}
	authorized := auction.Selection.SignedTime
	if recovery.Notice != nil {
		authorized = recovery.Notice.Notice.NoticeTime
	}
	expected, err := protocol.MarshalSSZ(&circuitStart{auction.Selection.AuctionID, selection, facts.Recovery, authorized})
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, expected) || facts.Auction != auction.Selection.AuctionID || facts.Selection != selection ||
		facts.Recovery.RecoveryRound != recovery.RecoveryRound || recovery.Notice != nil && facts.Recovery.Notice.Notice != recovery.Notice.Notice ||
		!facts.Window.CoversDeliveryWindow(authorized, recovery.WindowStart(auction.Selection), end, obs.At) {
		return errors.Join(ErrConflictingSigningIntent, errors.New("inconsistent Direct absence evidence"))
	}
	return nil
}

// RecordCircuitExchange keeps per-relay facts for the signed responsibility,
// including interrupted transmissions that cannot authorize an absence judgment.
func RecordCircuitExchange(db ethdb.KeyValueStore, height, round uint64, window *protocol.CircuitWindow, interrupted bool) error {
	if window == nil {
		return nil
	} // No signed material was sent on an authenticated circuit.
	key := append([]byte(circuitTransmissionPrefix), deliveryKey(height, round)...)
	key = append(key, window.Gateway...)
	var history struct {
		FirstSentNanos, Transmissions, Interruptions uint64
		Last                                         protocol.CircuitWindow
	}
	prior, err := readOptional(db, key)
	if err != nil {
		return err
	}
	if prior != nil {
		if err = protocol.UnmarshalSSZ(&history, prior); err != nil {
			return err
		}
	} else {
		history.FirstSentNanos = window.SentNanos
	}
	history.Transmissions++
	if interrupted {
		history.Interruptions++
	}
	history.Last = *window
	raw, err := protocol.MarshalSSZ(&history)
	if err != nil {
		return err
	}
	return putSynced(db, key, raw)
}

// A closed recovery round supersedes its interrupted exchanges. For the final
// round a durable receipt (or reused prepared delivery) must close the circuit.
func stageCircuitDuties(db ethdb.KeyValueStore, batch ethdb.Batch, body protocol.ResultBody, kind protocol.CommitResult) error {
	auction, _ := body.Auction()
	h := body.BuildContext().Height
	selection, err := auction.Selection.SelectionID()
	if err != nil {
		return err
	}
	for _, namespace := range []string{circuitStartPrefix, circuitJudgmentPrefix, circuitTransmissionPrefix} {
		prefix := append([]byte(namespace), deliveryPrefix(h)...)
		if err := visitRetiredRows(db, batch, prefix, func(k, v []byte) error {
			return checkRetiredCircuit(db, body, kind, selection, namespace, k[len(prefix):], v, batch != nil)
		}); err != nil {
			return err
		}
	}
	return nil
}

func checkRetiredCircuit(db ethdb.KeyValueStore, body protocol.ResultBody, kind protocol.CommitResult, selection common.Hash, namespace string, suffix, v []byte, retiring bool) error {
	auction, _ := body.Auction()
	h := body.BuildContext().Height
	if len(suffix) < 8 {
		return errors.New("invalid circuit journal")
	}
	round := binary.BigEndian.Uint64(suffix)
	matchesRecovery := func(recovery protocol.DeliveryRecovery) bool {
		return recovery.RecoveryRound == round &&
			protocol.CompatibleDecisionWindow(auction.Open, recovery.WindowStart(auction.Selection), auction.Decision.DecisionWindowStart)
	}
	if namespace == circuitStartPrefix {
		var start circuitStart
		if err := protocol.UnmarshalSSZ(&start, v); err != nil {
			return err
		}
		if start.Selection != selection || start.Auction != auction.Selection.AuctionID || !matchesRecovery(start.Recovery) {
			return errors.New("circuit started for another responsibility")
		}
		if !retiring || start.Recovery.WindowStart(auction.Selection) != auction.Decision.DecisionWindowStart {
			return nil
		}
		received, err := db.Has(deliveryKey(h, round))
		if err != nil || received {
			return err
		}
		prepared, err := HasPreparedDelivery(db, h)
		if err != nil || !prepared || kind == protocol.NoReveal {
			return errors.Join(err, errors.New("unclosed final delivery circuit"))
		}
		return nil
	}
	exists, err := db.Has(append([]byte(circuitStartPrefix), deliveryKey(h, round)...))
	if err != nil || !exists {
		return errors.Join(err, errors.New("missing circuit start"))
	}
	if namespace == circuitJudgmentPrefix {
		var judgment protocol.CircuitJudgment
		if err := protocol.UnmarshalSSZ(&judgment, v); err != nil {
			return err
		}
		if judgment.Auction != auction.Selection.AuctionID || judgment.Selection != selection || !matchesRecovery(judgment.Recovery) {
			return errors.New("circuit judgment differs from responsibility")
		}
	}
	return nil
}
