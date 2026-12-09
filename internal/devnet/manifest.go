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
	for i := 0; i <= len(m.Sequencers); i++ {
		role := &m.Validator
		var owner common.Address
		if i > 0 {
			member := &m.Sequencers[i-1]
			role, owner = &member.Role, member.Owner
		}
		var seed [32]byte
		seed[31] = byte(i + 1)
		key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed[:])
		if err != nil {
			return err
		}
		if !bytes.Equal(role.Key, key.PublicKey().Bytes()) {
			return fmt.Errorf("devnet recipe needs fixture key for role %d", i)
		}
		digest := protocol.GenesisProofDigest(protocol.NetworkInstanceID(m.Instance), uint64(i), owner, role.Beneficiary, protocol.SigningKey{Algorithm: role.Algorithm, PublicKey: role.Key})
		role.ProofOfPossession, err = key.SignDeterministic(digest[:], nil)
		if err != nil {
			return err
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
