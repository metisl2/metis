package storage

import (
	"bytes"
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

// LoadReplay reads one canonical height independently of its available evidence.
// The caller compares the context to the authenticated parent and network.
func LoadReplay(db ethdb.KeyValueReader, height uint64) (*protocol.ReplayRecord, common.Hash, error) {
	raw, err := db.Get(ReplayKey(height))
	if err != nil {
		return nil, common.Hash{}, err
	}
	hash, err := protocol.ReplayRecordHash(height, raw)
	if err != nil {
		return nil, common.Hash{}, err
	}
	var replay protocol.ReplayRecord
	if err := replay.UnmarshalPublicSSZ(raw); err != nil {
		return nil, common.Hash{}, err
	}
	if err := replay.CheckIdentity(height); err != nil {
		return nil, common.Hash{}, err
	}
	if replay.PublicOnly() {
		missing, err := db.Has(MissingCandidateKey(height))
		if err != nil {
			return nil, common.Hash{}, err
		}
		if !missing {
			original, err := db.Get(InvalidCandidateKey(height))
			if err != nil {
				return nil, common.Hash{}, err
			}
			replay, err = replay.WithCandidate(original)
			if err != nil {
				return nil, common.Hash{}, err
			}
		}
	}
	return &replay, hash, nil
}

// CheckInstalledReplay authenticates a loaded body and header against the
// committed BlockID. The caller supplies its trusted network and parent.
func CheckInstalledReplay(db ethdb.KeyValueReader, r *protocol.ReplayRecord) error {
	body, err := r.BodyRoot()
	if err != nil || body != r.Header.BodyRoot {
		return errors.Join(err, errors.New("installed replay body root mismatch"))
	}
	header, err := protocol.HashTreeRoot(&r.Header)
	if err != nil {
		return err
	}
	id := protocol.DeriveBlockID(protocol.HeaderRoot(header))
	commit, err := db.Get(CommitKey(r.Header.Height))
	if err != nil || !bytes.Equal(commit, id[:]) {
		return errors.Join(err, errors.New("installed replay header differs from commit"))
	}
	return nil
}

func storeCanonicalReplay(rows ethdb.KeyValueWriter, replay *protocol.ReplayRecord) (common.Hash, error) {
	height := replay.Header.Height
	if err := replay.CheckIdentity(height); err != nil {
		return common.Hash{}, err
	}
	raw, err := replay.PublicSSZ()
	if err != nil {
		return common.Hash{}, err
	}
	hash, err := protocol.ReplayRecordHash(height, raw)
	if err != nil {
		return common.Hash{}, err
	}
	if replay.PublicOnly() {
		if err := rows.Put(MissingCandidateKey(height), []byte{1}); err != nil {
			return common.Hash{}, err
		}
	} else if protocol.CommitResult(replay.Header.Kind) == protocol.InvalidPayload {
		if err := rows.Put(InvalidCandidateKey(height), replay.OriginalInput); err != nil {
			return common.Hash{}, err
		}
		if err := rows.Delete(MissingCandidateKey(height)); err != nil {
			return common.Hash{}, err
		}
	}
	if err = rows.Put(ReplayKey(height), raw); err != nil {
		return common.Hash{}, err
	}
	return hash, nil
}

// StoreRangeReplay binds a canonical record to its verified range certificate or proof.
func StoreRangeReplay(rows ethdb.KeyValueWriter, replay *protocol.ReplayRecord, key []byte, id common.Hash) error {
	hash, err := storeCanonicalReplay(rows, replay)
	if err != nil {
		return err
	}
	return rows.Put(key, append(id.Bytes(), hash[:]...))
}

// StoreReplay stages a verified native record and its openings, or the identity
// of an unsigned Accepted record. The caller commits the entire archive batch.
func StoreReplay(rows ethdb.KeyValueWriter, replay *protocol.ReplayRecord, signed *protocol.Record) error {
	height := replay.Header.Height
	hash, err := storeCanonicalReplay(rows, replay)
	if err != nil {
		return err
	}
	if signed == nil {
		return rows.Put(AuthenticatedReplayKey(height), hash[:])
	}
	inputs, err := signed.ReplayInputs()
	if err != nil || !inputs.EqualInputs(replay) {
		return errors.New("signed history differs from replay record")
	}
	auth, err := replay.Obligations()
	if err != nil {
		return err
	}
	if len(signed.SignerKeys) != len(auth.Roles()) {
		return errors.New("missing historical signer keys")
	}
	network := protocol.NetworkInstanceID(replay.BuildContext().NetworkInstanceID)
	witness := storedSignatures{Algorithms: make([]uint16, len(signed.SignerKeys)), Sidecar: protocol.SignatureSidecar{RecordHash: hash, Signatures: signed.RawSignatures()}}
	for i, key := range signed.SignerKeys {
		if key.ID(network) != auth.Roles()[i].KeyID {
			return errors.New("historical signer key differs from replay obligation")
		}
		witness.Algorithms[i] = key.Algorithm
	}
	if err := checkRevealOpenings(auth.Reveals(), signed.KeyRevealWitnesses); err != nil {
		return err
	}
	if protocol.CommitResult(replay.Header.Kind) == protocol.Normal {
		// Every NORMAL reveal, even a business rejection, has a valid opening.
		for _, sidecar := range signed.KeyRevealWitnesses {
			if err := rows.Put(publicKeyKey(network, sidecar.Reveal.KeyID), sidecar.PublicKey); err != nil {
				return err
			}
			if err := ArchiveKeyRevealPoP(rows, network, sidecar.Reveal, height, sidecar.Proof); err != nil {
				return err
			}
		}
	} else {
		// Fault evidence can include an intentionally malformed public key.
		witness.Sidecar.KeyRevealWitnesses = signed.KeyRevealWitnesses
	}
	encoded, err := protocol.MarshalSSZ(&witness)
	if err != nil {
		return err
	}
	return rows.Put(SignatureSidecarKey(height), encoded)
}

func checkRevealOpenings(auth []protocol.KeyRevealAuthStatement, openings []protocol.KeyRevealSidecar) error {
	if len(auth) != len(openings) {
		return protocol.ErrKeyRevealUnavailable
	}
	for i, statement := range auth {
		if !statement.MatchPreimages(&openings[i]) {
			return protocol.ErrKeyRevealUnavailable
		}
	}
	return nil
}

func loadSignatures(db ethdb.KeyValueReader, replay *protocol.ReplayRecord, hash common.Hash) (*storedSignatures, error) {
	height := replay.Header.Height
	sidecar, err := readOptional(db, SignatureSidecarKey(height))
	if err != nil {
		return nil, err
	}
	if sidecar == nil {
		return nil, ErrSignedRecordUnavailable
	}
	var witness storedSignatures
	if err := protocol.UnmarshalSSZ(&witness, sidecar); err != nil {
		return nil, err
	}
	if hash != witness.Sidecar.RecordHash {
		return nil, errors.New("signature sidecar differs from replay record")
	}
	if len(witness.Sidecar.Signatures) != replay.SignatureCount() || len(witness.Algorithms) != replay.SignatureCount() {
		return nil, errors.New("incomplete stored native signatures")
	}
	return &witness, nil
}

func ReadSignedHeader(db ethdb.KeyValueReader, height uint64) (protocol.SignedHeader, error) {
	replay, hash, err := LoadReplay(db, height)
	if err != nil {
		return protocol.SignedHeader{}, err
	}
	witness, err := loadSignatures(db, replay, hash)
	if err != nil {
		return protocol.SignedHeader{}, err
	}
	signatures := witness.Sidecar.Signatures
	return protocol.SignedHeader{Header: replay.Header, Signature: signatures[len(signatures)-1]}, nil
}

func ReadSignedRecord(db ethdb.KeyValueReader, height uint64) ([]byte, error) {
	replay, hash, err := LoadReplay(db, height)
	if err != nil {
		return nil, err
	}
	record, err := LoadSignedRecord(db, replay, hash)
	if err != nil {
		return nil, err
	}
	return protocol.MarshalSSZ(record)
}

// LoadSignedRecord resolves native material for the unmodified pair from
// LoadReplay. The caller independently verifies signatures and role authority.
func LoadSignedRecord(db ethdb.KeyValueReader, replay *protocol.ReplayRecord, hash common.Hash) (_ *protocol.Record, err error) {
	// Independent archives can supply a complete signed representation when
	// any retained opening is unavailable. Database failures must propagate.
	defer func() {
		if errors.Is(err, protocol.ErrPublicKeyUnavailable) || errors.Is(err, protocol.ErrKeyRevealUnavailable) {
			err = errors.Join(ErrSignedRecordUnavailable, err)
		}
	}()
	witness, err := loadSignatures(db, replay, hash)
	if err != nil {
		return nil, err
	}
	auth, err := replay.Obligations()
	if err != nil {
		return nil, err
	}
	network := protocol.NetworkInstanceID(replay.BuildContext().NetworkInstanceID)
	keys := make([]protocol.SigningKey, len(auth.Roles()))
	for i, role := range auth.Roles() {
		algorithm := witness.Algorithms[i]
		key, err := readPublicKey(db, network, algorithm, role.KeyID)
		if err != nil {
			return nil, err
		}
		keys[i] = protocol.SigningKey{Algorithm: algorithm, PublicKey: key}
	}
	if protocol.CommitResult(replay.Header.Kind) == protocol.Normal {
		if len(witness.Sidecar.KeyRevealWitnesses) != 0 {
			return nil, errors.New("unexpected inline NORMAL reveal witnesses")
		}
		for _, obligation := range auth.Reveals() {
			ref := obligation.Commitment()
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
	} else if err := checkRevealOpenings(auth.Reveals(), witness.Sidecar.KeyRevealWitnesses); err != nil {
		return nil, err
	}
	return replay.WithWitnesses(witness.Sidecar.Signatures, keys, witness.Sidecar.KeyRevealWitnesses)
}
