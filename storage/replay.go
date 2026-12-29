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

// ReplayRow describes availability in one read view. Only an explicit
// missing marker can produce a row without a native record.
type ReplayRow struct {
	native     *protocol.NativeReplay
	publicOnly *protocol.PublicReplay
}

func (r ReplayRow) Public() protocol.PublicReplay {
	if r.native != nil {
		return r.native.Public()
	}
	if r.publicOnly != nil {
		return *r.publicOnly
	}
	return protocol.PublicReplay{}
}

func (r ReplayRow) Native() (protocol.NativeReplay, bool) {
	if r.native == nil {
		return protocol.NativeReplay{}, false
	}
	return *r.native, true
}

func (r ReplayRow) RequireNative() (protocol.NativeReplay, error) {
	if r.native != nil {
		return *r.native, nil
	}
	if r.publicOnly != nil {
		return protocol.NativeReplay{}, protocol.ErrMissingCandidate
	}
	return protocol.NativeReplay{}, errors.New("uninitialized replay row")
}

func LoadPublicReplay(db ethdb.KeyValueReader, height uint64) (protocol.PublicReplay, error) {
	raw, err := db.Get(ReplayKey(height))
	if err != nil {
		return protocol.PublicReplay{}, err
	}
	p, err := protocol.DecodePublicReplay(raw)
	if err != nil {
		return protocol.PublicReplay{}, err
	}
	if err = p.CheckIdentity(height); err != nil {
		return protocol.PublicReplay{}, err
	}
	return p, nil
}

func LoadReplay(db ethdb.KeyValueReader, height uint64) (ReplayRow, error) {
	p, err := LoadPublicReplay(db, height)
	if err != nil {
		return ReplayRow{}, err
	}
	return OpenReplay(db, p)
}

// OpenReplay resolves private material for an installed public record
// already loaded from the same read view.
func OpenReplay(db ethdb.KeyValueReader, p protocol.PublicReplay) (ReplayRow, error) {
	height := p.Header().Height
	var original []byte
	if p.Kind() == protocol.InvalidPayload {
		missing, err := db.Has(MissingCandidateKey(height))
		if err != nil {
			return ReplayRow{}, err
		}
		if missing {
			return ReplayRow{publicOnly: &p}, nil
		}
		original, err = db.Get(InvalidCandidateKey(height))
		if err != nil {
			return ReplayRow{}, err
		}
		if len(original) == 0 {
			return ReplayRow{}, errors.New("empty installed invalid candidate")
		}
	}
	// KeyValueReader does not grant exclusive ownership of Get results.
	f, err := p.OpenNative(original)
	if err != nil {
		return ReplayRow{}, err
	}
	return ReplayRow{native: &f}, nil
}

func LoadNativeReplay(db ethdb.KeyValueReader, height uint64) (protocol.NativeReplay, error) {
	row, err := LoadReplay(db, height)
	if err != nil {
		return protocol.NativeReplay{}, err
	}
	return row.RequireNative()
}

// CheckInstalledReplay authenticates a loaded body and header against the
// committed BlockID. The caller supplies its trusted network and parent.
func CheckInstalledReplay(db ethdb.KeyValueReader, r protocol.PublicReplay) error {
	h := r.Header()
	body, err := r.Body().BodyRoot()
	if err != nil || body != h.BodyRoot {
		return errors.Join(err, errors.New("installed replay body root mismatch"))
	}
	header, err := protocol.HashTreeRoot(&h)
	if err != nil {
		return err
	}
	id := protocol.DeriveBlockID(protocol.HeaderRoot(header))
	commit, err := db.Get(CommitKey(h.Height))
	if err != nil || !bytes.Equal(commit, id[:]) {
		return errors.Join(err, errors.New("installed replay header differs from commit"))
	}
	return nil
}

func storePublic(rows ethdb.KeyValueWriter, p protocol.PublicReplay) error {
	if p.Kind() == 0 {
		return errors.New("empty replay")
	}
	raw, err := p.MarshalSSZ()
	if err != nil {
		return err
	}
	return rows.Put(ReplayKey(p.Header().Height), raw)
}

// StorePublicPenalty stages a new, independently authorized Accepted
// penalty. It must never be used to replace an installed native record.
func StorePublicPenalty(rows ethdb.KeyValueWriter, p protocol.PublicReplay) error {
	if p.Kind() != protocol.InvalidPayload {
		return errors.New("expected public penalty")
	}
	if err := storePublic(rows, p); err != nil {
		return err
	}
	h := p.Header().Height
	if err := rows.Put(MissingCandidateKey(h), []byte{1}); err != nil {
		return err
	}
	hash := p.RecordHash()
	return rows.Put(AuthenticatedReplayKey(h), hash[:])
}

func storeNative(rows ethdb.KeyValueWriter, f protocol.NativeReplay) error {
	p := f.Public()
	if err := storePublic(rows, p); err != nil {
		return err
	}
	if p.Kind() != protocol.InvalidPayload {
		return nil
	}
	h := p.Header().Height
	if err := rows.Put(InvalidCandidateKey(h), f.AppendOriginal(nil)); err != nil {
		return err
	}
	return rows.Delete(MissingCandidateKey(h))
}

// StoreRangeReplay binds the new suffix to its verified range proof.
func StoreRangeReplay(rows ethdb.KeyValueWriter, f protocol.NativeReplay, key []byte, id common.Hash) error {
	if err := storeNative(rows, f); err != nil {
		return err
	}
	hash := f.Public().RecordHash()
	return rows.Put(key, append(id.Bytes(), hash[:]...))
}

// StoreNativeReplay stages signed history or the public identity of a
// complete unsigned Accepted record in the caller's archive batch.
func StoreNativeReplay(rows ethdb.KeyValueWriter, f protocol.NativeReplay, signed *protocol.Record) error {
	if signed != nil {
		if !f.Matches(signed) {
			return errors.New("signed history differs from replay record")
		}
		return storeSigned(rows, f, signed)
	}
	if err := storeNative(rows, f); err != nil {
		return err
	}
	hash := f.Public().RecordHash()
	return rows.Put(AuthenticatedReplayKey(f.Public().Header().Height), hash[:])
}

// StoreSignedReplay preserves only the signatures and openings bound to this
// exact replay. As with StoreNativeReplay the caller supplies authorization.
func StoreSignedReplay(rows ethdb.KeyValueWriter, m protocol.SignedRecord) error {
	fields := m.Fields()
	return storeSigned(rows, m.Native(), &fields)
}

func storeSigned(rows ethdb.KeyValueWriter, f protocol.NativeReplay, signed *protocol.Record) error {
	if err := storeNative(rows, f); err != nil {
		return err
	}
	replay := f.Public()
	height, hash := replay.Header().Height, replay.RecordHash()
	auth, err := replay.Obligations()
	if err != nil {
		return err
	}
	roles := auth.Roles()
	if len(signed.SignerKeys) != len(roles) {
		return errors.New("missing historical signer keys")
	}
	network := protocol.NetworkInstanceID(replay.Body().BuildContext().NetworkInstanceID)
	witness := storedSignatures{Algorithms: make([]uint16, len(signed.SignerKeys)), Sidecar: protocol.SignatureSidecar{RecordHash: hash, Signatures: signed.RawSignatures()}}
	for i, key := range signed.SignerKeys {
		if key.ID(network) != roles[i].KeyID {
			return errors.New("historical signer key differs from replay obligation")
		}
		witness.Algorithms[i] = key.Algorithm
	}
	if err := checkRevealOpenings(auth.Reveals(), signed.KeyRevealWitnesses); err != nil {
		return err
	}
	if replay.Kind() == protocol.Normal {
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

func loadSignatures(db ethdb.KeyValueReader, replay protocol.PublicReplay) (*storedSignatures, error) {
	height := replay.Header().Height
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
	if replay.RecordHash() != witness.Sidecar.RecordHash {
		return nil, errors.New("signature sidecar differs from replay record")
	}
	if len(witness.Sidecar.Signatures) != replay.Body().SignatureCount() || len(witness.Algorithms) != replay.Body().SignatureCount() {
		return nil, errors.New("incomplete stored native signatures")
	}
	return &witness, nil
}

func ReadSignedHeader(db ethdb.KeyValueReader, height uint64) (protocol.SignedHeader, error) {
	replay, err := LoadPublicReplay(db, height)
	if err != nil {
		return protocol.SignedHeader{}, err
	}
	return LoadSignedHeader(db, replay)
}

// LoadSignedHeader reads the signature bound to a previously loaded row.
func LoadSignedHeader(db ethdb.KeyValueReader, replay protocol.PublicReplay) (protocol.SignedHeader, error) {
	witness, err := loadSignatures(db, replay)
	if err != nil {
		return protocol.SignedHeader{}, err
	}
	signatures := witness.Sidecar.Signatures
	return protocol.SignedHeader{Header: replay.Header(), Signature: signatures[len(signatures)-1]}, nil
}

func ReadSignedRecord(db ethdb.KeyValueReader, height uint64) ([]byte, error) {
	row, err := LoadReplay(db, height)
	if err != nil {
		return nil, err
	}
	raw, _, err := EncodeSignedRecord(db, row)
	return raw, err
}

// EncodeSignedRecord shares the historical material checks with native
// verification. Archive export needs the same reveal openings separately.
func EncodeSignedRecord(db ethdb.KeyValueReader, row ReplayRow) ([]byte, []protocol.KeyRevealSidecar, error) {
	m, err := loadSignedMaterials(db, row)
	if err != nil {
		return nil, nil, err
	}
	raw, err := m.native.MarshalSignedSSZ(m.sidecar.Signatures, m.keys, m.sidecar.KeyRevealWitnesses)
	if err != nil {
		return nil, nil, err
	}
	return raw, m.sidecar.KeyRevealWitnesses, nil
}

// LoadSignedRecord resolves native material for a row from
// LoadReplay. The caller independently verifies signatures and role authority.
func LoadSignedRecord(db ethdb.KeyValueReader, row ReplayRow) (*protocol.Record, error) {
	m, err := loadSignedMaterials(db, row)
	if err != nil {
		return nil, err
	}
	return m.native.WithWitnesses(m.sidecar.Signatures, m.keys, m.sidecar.KeyRevealWitnesses)
}

// LoadSignedMaterials retains the already opened replay from this row.
// No second candidate is materialized to verify or compare a signed record.
func LoadSignedMaterials(db ethdb.KeyValueReader, row ReplayRow) (protocol.SignedRecord, error) {
	m, err := loadSignedMaterials(db, row)
	if err != nil {
		return protocol.SignedRecord{}, err
	}
	return m.native.TakeWitnesses(m.sidecar.Signatures, m.keys, m.sidecar.KeyRevealWitnesses)
}

// CheckSignedRecord checks reconstructibility in one read view. It does not
// verify signatures or grant permission to sign or install this height.
func CheckSignedRecord(db ethdb.KeyValueReader, row ReplayRow) error {
	m, err := loadSignedMaterials(db, row)
	if err != nil {
		return err
	}
	return m.native.CheckWitnesses(m.sidecar.Signatures, m.keys, m.sidecar.KeyRevealWitnesses)
}

type signedMaterials struct {
	native  protocol.NativeReplay
	sidecar protocol.SignatureSidecar
	keys    []protocol.SigningKey
}

func loadSignedMaterials(db ethdb.KeyValueReader, row ReplayRow) (_ *signedMaterials, err error) {
	replay := row.Public()
	if replay.Kind() == 0 {
		return nil, errors.New("uninitialized replay row")
	}
	// Independent archives can supply a complete signed representation when
	// any retained opening is unavailable. Database failures must propagate.
	defer func() {
		if errors.Is(err, protocol.ErrPublicKeyUnavailable) || errors.Is(err, protocol.ErrKeyRevealUnavailable) {
			err = errors.Join(ErrSignedRecordUnavailable, err)
		}
	}()
	witness, err := loadSignatures(db, replay)
	if err != nil {
		return nil, err
	}
	native, err := row.RequireNative()
	if err != nil {
		return nil, err
	}
	auth, err := replay.Obligations()
	if err != nil {
		return nil, err
	}
	network := protocol.NetworkInstanceID(replay.Body().BuildContext().NetworkInstanceID)
	roles := auth.Roles()
	keys := make([]protocol.SigningKey, len(roles))
	for i, role := range roles {
		algorithm := witness.Algorithms[i]
		key, err := readPublicKey(db, network, algorithm, role.KeyID)
		if err != nil {
			return nil, err
		}
		// Get may reuse the same backing buffer on the next lookup.
		keys[i] = protocol.SigningKey{Algorithm: algorithm, PublicKey: bytes.Clone(key)}
	}
	if replay.Kind() == protocol.Normal {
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
			key = bytes.Clone(key)
			proof, err := ReadArchivedKeyRevealPoP(db, network, ref, math.MaxUint64)
			if err != nil {
				return nil, err
			}
			witness.Sidecar.KeyRevealWitnesses = append(witness.Sidecar.KeyRevealWitnesses, protocol.KeyRevealSidecar{Reveal: ref, PublicKey: key, Proof: bytes.Clone(proof)})
		}
	} else if err := checkRevealOpenings(auth.Reveals(), witness.Sidecar.KeyRevealWitnesses); err != nil {
		return nil, err
	}
	return &signedMaterials{native, witness.Sidecar, keys}, nil
}
