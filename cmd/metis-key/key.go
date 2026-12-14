package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/internal/cli"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
)

type nativeKeyOptions struct {
	file, passwordFile, keyARN, network string
}

func (o *nativeKeyOptions) instance() (protocol.NetworkInstanceID, error) {
	var id common.Hash
	if err := id.UnmarshalText([]byte(o.network)); err != nil {
		return protocol.NetworkInstanceID{}, fmt.Errorf("network instance: %w", err)
	}
	return protocol.NetworkInstanceID(id), nil
}

func (o *nativeKeyOptions) open(ctx context.Context) (signing.Key, protocol.SigningKey, error) {
	key, err := signing.OpenNativeKey(ctx, o.file, o.passwordFile, o.keyARN)
	if err != nil {
		return nil, protocol.SigningKey{}, err
	}
	pub, err := signer.NativeSigningKey(key)
	return key, pub, err
}

// Key operations take the network instance explicitly so offline operators can
// verify the intended network before submitting either step.
func nativeKeyCommand() *cobra.Command {
	root := cli.Group("native", "Prepare network-scoped consensus key registrations")
	var options nativeKeyOptions
	root.PersistentFlags().StringVar(&options.file, "key-file", "", "Metis Keystore V1 key file")
	root.PersistentFlags().StringVar(&options.passwordFile, "password-file", "", "file containing the encryption password")
	root.PersistentFlags().StringVar(&options.keyARN, "kms-key-arn", "", "immutable ML-DSA-65 AWS KMS key ARN")
	root.PersistentFlags().StringVar(&options.network, "instance", "", "32-byte network instance in hex")
	root.AddCommand(options.publicCommand(), options.revealCommand(), options.genesisProofCommand())
	_ = root.MarkPersistentFlagRequired("instance")
	root.MarkFlagsOneRequired("key-file", "kms-key-arn")
	root.MarkFlagsMutuallyExclusive("key-file", "kms-key-arn")
	root.MarkFlagsMutuallyExclusive("password-file", "kms-key-arn")
	root.MarkFlagsRequiredTogether("key-file", "password-file")
	for _, cmd := range root.Commands() {
		cmd.Long = cmd.Short + ". Provide --key-file and --password-file for a local Keystore, or --kms-key-arn for an immutable AWS KMS signing key."
		cmd.RunE = cli.WithSignals(cmd.RunE)
	}
	return root
}

func (o *nativeKeyOptions) publicCommand() *cobra.Command {
	return &cobra.Command{Use: "public", Short: "Print the native public key and network-scoped KeyID", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		id, err := o.instance()
		if err != nil {
			return err
		}
		_, pub, err := o.open(cmd.Context())
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			Algorithm uint16
			PublicKey hexutil.Bytes
			KeyID     common.Hash
		}{pub.Algorithm, pub.PublicKey, common.Hash(pub.ID(id))})
	}}
}

func (o *nativeKeyOptions) revealCommand() *cobra.Command {
	var hub string
	var sequence uint64
	reveal := &cobra.Command{Use: "reveal", Short: "Sign a pending request and print the hex-encoded SSZ KeyRevealSidecar", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		id, err := o.instance()
		if err != nil {
			return err
		}
		if sequence == 0 || !common.IsHexAddress(hub) || common.HexToAddress(hub) == (common.Address{}) {
			return errors.New("expected a nonzero request sequence and Hub address")
		}
		key, pub, err := o.open(cmd.Context())
		if err != nil {
			return err
		}
		request := protocol.HubRequest{Sequence: sequence, Instance: id, KeyID: pub.ID(id)}
		proof, err := key.SignDigest(cmd.Context(), signing.MLDSA65, request.ProofDigest(common.HexToAddress(hub)))
		if err != nil {
			return err
		}
		sidecar, err := protocol.NewKeyRevealSidecar(id, sequence, pub.Algorithm, pub.PublicKey, proof[:])
		if err != nil {
			return err
		}
		raw, err := protocol.MarshalSSZ(&sidecar)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), hexutil.Encode(raw))
		return err
	}}
	reveal.Flags().StringVar(&hub, "hub", "", "RequestHub contract address")
	reveal.Flags().Uint64Var(&sequence, "sequence", 0, "pending request sequence")
	cli.RequireFlags(reveal, "sequence", "hub")
	return reveal
}

func (o *nativeKeyOptions) genesisProofCommand() *cobra.Command {
	var role, owner, beneficiary string
	var index uint64
	genesisProof := &cobra.Command{Use: "genesis-proof", Short: "Sign a Genesis role registration", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		instance, err := o.instance()
		if err != nil {
			return err
		}
		if !common.IsHexAddress(beneficiary) || common.HexToAddress(beneficiary) == (common.Address{}) {
			return errors.New("expected nonzero genesis beneficiary")
		}
		switch role {
		case "validator":
			if cmd.Flags().Changed("index") || cmd.Flags().Changed("owner") {
				return errors.New("validator cannot have an index or owner")
			}
		case "sequencer":
			if !cmd.Flags().Changed("index") || !common.IsHexAddress(owner) || common.HexToAddress(owner) == (common.Address{}) {
				return errors.New("sequencer requires an index and nonzero owner")
			}
		default:
			return errors.New("expected role validator or sequencer")
		}
		key, pub, err := o.open(cmd.Context())
		if err != nil {
			return err
		}
		var digest common.Hash
		if role == "validator" {
			digest = protocol.ValidatorGenesisProofDigest(instance, common.HexToAddress(beneficiary), pub)
		} else {
			digest = protocol.SequencerGenesisProofDigest(instance, index, common.HexToAddress(owner), common.HexToAddress(beneficiary), pub)
		}
		pop, err := key.SignDigest(cmd.Context(), signing.MLDSA65, digest)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), hexutil.Encode(pop[:]))
		return err
	}}
	genesisProof.Flags().StringVar(&role, "role", "", "validator or sequencer")
	genesisProof.Flags().Uint64Var(&index, "index", 0, "permanent sequencer index, starting at zero")
	genesisProof.Flags().StringVar(&owner, "owner", "", "Genesis sequencer owner")
	genesisProof.Flags().StringVar(&beneficiary, "beneficiary", "", "Genesis reward beneficiary")
	cli.RequireFlags(genesisProof, "beneficiary", "role")
	return genesisProof
}
