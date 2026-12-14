package devnet

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
)

// PrepareManifest assigns one instance to a development network directory.
func PrepareManifest(network, template string, chainID uint64) error {
	m, err := genesis.ReadManifest(template)
	if err != nil {
		return err
	}
	if chainID != 0 {
		m.ChainID = chainID
	}
	path := filepath.Join(network, "manifest.json")
	existing, err := genesis.ReadManifest(path)
	switch {
	case err == nil:
		m.Instance = existing.Instance
	case errors.Is(err, os.ErrNotExist):
		rand.Read(m.Instance[:])
	default:
		return err
	}
	// The devnet owns these deterministic fixture seeds. A different instance
	// requires new proofs even when all public keys and owners stay the same.
	sign := func(role *genesis.Role, fixtureSeed byte, digest common.Hash) error {
		var seed [32]byte
		seed[31] = fixtureSeed
		key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed[:])
		if err != nil {
			return err
		}
		if !bytes.Equal(role.Key, key.PublicKey().Bytes()) {
			return fmt.Errorf("devnet recipe needs fixture key %d", fixtureSeed)
		}
		role.ProofOfPossession, err = key.SignDeterministic(digest[:], nil)
		return err
	}
	networkID := protocol.NetworkInstanceID(m.Instance)
	validator := &m.Validator
	digest := protocol.ValidatorGenesisProofDigest(networkID, validator.Beneficiary, protocol.SigningKey{Algorithm: validator.Algorithm, PublicKey: validator.Key})
	if signErr := sign(validator, 1, digest); signErr != nil {
		return signErr
	}
	for i := range m.Sequencers {
		member := &m.Sequencers[i]
		digest := protocol.SequencerGenesisProofDigest(networkID, uint64(i), member.Owner, member.Beneficiary, protocol.SigningKey{Algorithm: member.Algorithm, PublicKey: member.Key})
		if signErr := sign(&member.Role, byte(i+2), digest); signErr != nil {
			return signErr
		}
	}
	if err == nil {
		if !reflect.DeepEqual(m, existing) {
			return errors.New("development manifest differs from the selected recipe")
		}
		return nil
	}
	if err := os.MkdirAll(network, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(network, ".manifest-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	out := json.NewEncoder(tmp)
	out.SetIndent("", "  ")
	if err := errors.Join(out.Encode(m), tmp.Close()); err != nil {
		return err
	}
	return os.Link(tmp.Name(), path)
}
