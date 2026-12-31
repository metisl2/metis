package storage

import (
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

var ErrSignedRecordUnavailable = errors.New("original signed record unavailable")

// storedSignatures resolves the historical role openings by the KeyIDs in replay.
type storedSignatures struct {
	Algorithms []uint16 `ssz-max:"2"`
	Sidecar    protocol.SignatureSidecar
}

func storeCanonicalReplay(rows ethdb.KeyValueWriter, replay *protocol.ReplayRecord) (common.Hash, error) {
	height := replay.Header.Height
	raw, err := protocol.MarshalSSZ(replay)
	if err != nil {
		return common.Hash{}, err
	}
	hash, err := protocol.ReplayRecordHash(height, raw)
	if err != nil {
		return common.Hash{}, err
	}
	if err = rows.Put(ReplayKey(height), raw); err != nil {
		return common.Hash{}, err
	}
	return hash, nil
}

// ReadRangeReference returns the proof or certificate ID and the canonical
// record digest. Offline Accepted rows store only a digest.
func ReadRangeReference(db ethdb.KeyValueReader, key []byte) (common.Hash, common.Hash, error) {
	raw, err := ReadRequired(db, key)
	if err != nil {
		return common.Hash{}, common.Hash{}, err
	}
	if len(raw) != 2*common.HashLength {
		return common.Hash{}, common.Hash{}, errors.New("invalid range evidence reference")
	}
	return common.Hash(raw[:common.HashLength]), common.Hash(raw[common.HashLength:]), nil
}

// StoreRangeReplay binds a canonical record to its verified range certificate or proof.
func StoreRangeReplay(rows ethdb.KeyValueWriter, replay *protocol.ReplayRecord, key []byte, id common.Hash) error {
	hash, err := storeCanonicalReplay(rows, replay)
	if err != nil {
		return err
	}
	return rows.Put(key, append(id.Bytes(), hash[:]...))
}

// StoreReplay stages native or offline Accepted history with its execution witness.
func StoreReplay(rows ethdb.KeyValueWriter, replay *protocol.ReplayRecord, signed *protocol.Record) error {
	height := replay.Header.Height
	hash, err := storeCanonicalReplay(rows, replay)
	if err != nil {
		return err
	}
	if signed == nil {
		return rows.Put(AuthenticatedReplayKey(height), hash[:])
	}
	if len(signed.SignerKeys) != replay.SignatureCount() {
		return errors.New("missing historical signer keys")
	}
	witness := storedSignatures{Algorithms: make([]uint16, len(signed.SignerKeys)), Sidecar: protocol.SignatureSidecar{RecordHash: hash, Signatures: signed.RawSignatures()}}
	if protocol.CommitResult(replay.Header.Kind) != protocol.Normal {
		// Fault evidence can include an intentionally malformed public key.
		witness.Sidecar.KeyRevealWitnesses = signed.KeyRevealWitnesses
	}
	// NORMAL openings are already staged by archiveKeyReveals. The Candidate
	// commitments form their ordered references, including business rejections.
	for i, key := range signed.SignerKeys {
		witness.Algorithms[i] = key.Algorithm
	}
	encoded, err := protocol.MarshalSSZ(&witness)
	if err != nil {
		return err
	}
	return rows.Put(SignatureSidecarKey(height), encoded)
}

// signedReplay reads the canonical inputs and their retained signature sidecar.
// The caller resolves only the openings its response requires.
func signedReplay(db ethdb.KeyValueReader, height uint64) (*protocol.ReplayRecord, *storedSignatures, error) {
	raw, err := ReadRequired(db, ReplayKey(height))
	if err != nil {
		return nil, nil, err
	}
	sidecar, err := readOptional(db, SignatureSidecarKey(height))
	if err != nil {
		return nil, nil, err
	}
	if sidecar == nil {
		return nil, nil, ErrSignedRecordUnavailable
	}
	var witness storedSignatures
	if err := protocol.UnmarshalSSZ(&witness, sidecar); err != nil {
		return nil, nil, err
	}
	hash, err := protocol.ReplayRecordHash(height, raw)
	if err != nil || hash != witness.Sidecar.RecordHash {
		return nil, nil, errors.New("signature sidecar differs from replay record")
	}
	var replay protocol.ReplayRecord
	if err := protocol.UnmarshalSSZ(&replay, raw); err != nil {
		return nil, nil, err
	}
	if len(witness.Sidecar.Signatures) != replay.SignatureCount() || len(witness.Algorithms) != replay.SignatureCount() {
		return nil, nil, errors.New("incomplete stored native signatures")
	}
	return &replay, &witness, nil
}

func ReadSignedHeader(db ethdb.KeyValueReader, height uint64) (protocol.SignedHeader, error) {
	replay, witness, err := signedReplay(db, height)
	if err != nil {
		return protocol.SignedHeader{}, err
	}
	signatures := witness.Sidecar.Signatures
	return protocol.SignedHeader{Header: replay.Header, Signature: signatures[len(signatures)-1]}, nil
}

func ReadSignedRecord(db ethdb.KeyValueReader, height uint64) (_ []byte, err error) {
	// Independent archives can supply a complete signed representation when
	// any retained opening is unavailable. Database failures must propagate.
	defer func() {
		if errors.Is(err, protocol.ErrPublicKeyUnavailable) || errors.Is(err, protocol.ErrKeyRevealUnavailable) {
			err = errors.Join(ErrSignedRecordUnavailable, err)
		}
	}()
	replay, witness, err := signedReplay(db, height)
	if err != nil {
		return nil, err
	}
	ids := []protocol.Hash{replay.BuildContext().ValidatorKeyID}
	if a, ok := replay.Auction(); ok {
		ids = []protocol.Hash{a.Winner.Bid.SequencerKeyID, replay.BuildContext().ValidatorKeyID}
	}
	keys := make([]protocol.SigningKey, len(ids))
	for i, id := range ids {
		algorithm := witness.Algorithms[i]
		key, err := readPublicKey(db, protocol.NetworkInstanceID(replay.BuildContext().NetworkInstanceID), algorithm, id)
		if err != nil {
			return nil, err
		}
		keys[i] = protocol.SigningKey{Algorithm: algorithm, PublicKey: key}
	}
	if protocol.CommitResult(replay.Header.Kind) == protocol.Normal {
		if len(witness.Sidecar.KeyRevealWitnesses) != 0 {
			return nil, errors.New("unexpected inline NORMAL reveal witnesses")
		}
		obligations, err := replay.KeyRevealAuthStatements()
		if err != nil {
			return nil, err
		}
		network := protocol.NetworkInstanceID(replay.BuildContext().NetworkInstanceID)
		for _, obligation := range obligations {
			ref := protocol.KeyRevealCommitment{Sequence: obligation.Context.Entity, Algorithm: obligation.Algorithm, KeyID: obligation.Context.KeyID, PoPCommitment: obligation.PoPCommitment}
			key, err := readPublicKey(db, network, ref.Algorithm, ref.KeyID)
			if err != nil {
				return nil, err
			}
			// The committed record authenticates this exact opening even if
			// a later native record updated its last-use height.
			proof, err := ReadArchivedKeyRevealPoP(db, network, ref, math.MaxUint64)
			if err != nil {
				return nil, err
			}
			witness.Sidecar.KeyRevealWitnesses = append(witness.Sidecar.KeyRevealWitnesses, protocol.KeyRevealSidecar{Reveal: ref, PublicKey: key, Proof: proof})
		}
	}
	record, err := replay.WithWitnesses(witness.Sidecar.Signatures, keys[:], witness.Sidecar.KeyRevealWitnesses)
	if err != nil {
		return nil, err
	}
	return protocol.MarshalSSZ(record)
}
