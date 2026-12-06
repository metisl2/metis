package main

import (
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
)

type nativeKeyOptions struct {
	file, passwordFile, network string
}

func (o *nativeKeyOptions) credentials() (protocol.NetworkInstanceID, string, error) {
	var id common.Hash
	if err := id.UnmarshalText([]byte(o.network)); err != nil {
		return protocol.NetworkInstanceID{}, "", fmt.Errorf("network instance: %w", err)
	}
	password, err := signing.ReadPasswordFile(o.passwordFile)
	if err == nil && password == "" {
		return protocol.NetworkInstanceID{}, "", errors.New("empty key password")
	}
	return protocol.NetworkInstanceID(id), password, err
}

// Key operations take the network instance explicitly so offline operators can
// verify the intended network before submitting either step.
func nativeKeyCommand() *cobra.Command {
	root := &cobra.Command{Use: "native-key", Short: "Prepare native consensus key registrations"}
	var options nativeKeyOptions
	root.PersistentFlags().StringVar(&options.file, "key-file", "", "encrypted native key file")
	root.PersistentFlags().StringVar(&options.passwordFile, "password-file", "", "file containing the encryption password")
	root.PersistentFlags().StringVar(&options.network, "instance", "", "32-byte network instance in hex")
	root.AddCommand(options.generateCommand(), options.revealCommand(), options.genesisProofCommand())
	return root
}

func (o *nativeKeyOptions) generateCommand() *cobra.Command {
	algorithm := protocol.MLDSA65Algorithm
	generate := &cobra.Command{Use: "generate", Short: "Create an encrypted key and print its public key and KeyID", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		id, password, err := o.credentials()
		if err != nil {
			return err
		}
		if algorithm != protocol.MLDSA65Algorithm {
			return protocol.ErrUnsupportedSignatureAlgorithm
		}
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			return err
		}
		if err = signer.SaveKey(o.file, password, key, keystore.StandardScryptN); err != nil {
			return err
		}
		pub := protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, PublicKey: key.PublicKey().Bytes()}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			Algorithm uint16
			PublicKey hexutil.Bytes
			KeyID     common.Hash
		}{pub.Algorithm, pub.PublicKey, common.Hash(pub.ID(id))})
	}}
	generate.Flags().Uint16Var(&algorithm, "algorithm", algorithm, "native signature algorithm ID")
	return generate
}

func (o *nativeKeyOptions) revealCommand() *cobra.Command {
	var hub string
	var sequence uint64
	reveal := &cobra.Command{Use: "reveal", Short: "Sign a pending request and print the hex-encoded SSZ KeyReveal", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		id, password, err := o.credentials()
		if err != nil {
			return err
		}
		if sequence == 0 || !common.IsHexAddress(hub) || common.HexToAddress(hub) == (common.Address{}) {
			return errors.New("expected a nonzero request sequence and Hub address")
		}
		key, err := signer.LoadKey(o.file, password, common.Address{})
		if err != nil {
			return err
		}
		pub := key.PublicKey()
		request := protocol.HubRequest{Sequence: sequence, Instance: id, KeyID: pub.ID(id)}
		proof, err := key.SignDigest(cmd.Context(), request.ProofDigest(common.HexToAddress(hub)))
		if err != nil {
			return err
		}
		raw, err := protocol.MarshalSSZ(&protocol.KeyReveal{Sequence: sequence, Algorithm: pub.Algorithm, PublicKey: pub.PublicKey, Proof: proof[:]})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), hexutil.Encode(raw))
		return err
	}}
	reveal.Flags().StringVar(&hub, "hub", "", "RequestHub contract address")
	reveal.Flags().Uint64Var(&sequence, "sequence", 0, "pending request sequence")
	return reveal
}

func (o *nativeKeyOptions) genesisProofCommand() *cobra.Command {
	var owner, beneficiary string
	var index uint64
	genesisProof := &cobra.Command{Use: "genesis-proof", Short: "Sign a Genesis role registration", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		instance, password, err := o.credentials()
		if err != nil {
			return err
		}
		if !common.IsHexAddress(beneficiary) || common.HexToAddress(beneficiary) == (common.Address{}) {
			return errors.New("expected nonzero genesis beneficiary")
		}
		if index > protocol.MaxSequencers || (index == 0 && owner != "") || (index > 0 && (!common.IsHexAddress(owner) || common.HexToAddress(owner) == (common.Address{}))) {
			return errors.New("genesis validator uses index zero and no owner; sequencers need a registered index and nonzero owner")
		}
		key, err := signer.LoadKey(o.file, password, common.Address{})
		if err != nil {
			return err
		}
		digest := protocol.GenesisProofDigest(instance, index, common.HexToAddress(owner), common.HexToAddress(beneficiary), key.PublicKey())
		pop, err := key.SignDigest(cmd.Context(), digest)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), hexutil.Encode(pop[:]))
		return err
	}}
	genesisProof.Flags().Uint64Var(&index, "index", 0, "zero for the validator or the Genesis sequencer index")
	genesisProof.Flags().StringVar(&owner, "owner", "", "Genesis sequencer owner")
	genesisProof.Flags().StringVar(&beneficiary, "beneficiary", "", "Genesis reward beneficiary")
	return genesisProof
}
