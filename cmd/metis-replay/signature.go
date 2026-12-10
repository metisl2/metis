package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/proofverify"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// An audit validates the public proof; historical installation additionally requires the STF.
func signatureCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "verify-signature-proof CONFIG JOURNAL ARTIFACT", Short: "Verify a public signature proof against a local verifier profile and expected journal", Args: cobra.ExactArgs(3)}
	dir := cmd.Flags().String("datadir", "", "closed node with the installed signature range")
	retain := cmd.Flags().Bool("retain", false, "retain verified evidence for serving the installed range")
	network := cmd.Flags().String("network", "", "approved Genesis network directory for the installed range")
	cmd.MarkFlagsRequiredTogether("datadir", "network")
	cmd.RunE = withReplaySignals(func(cmd *cobra.Command, args []string) error {
		config, err := jsonfile.Read[proofverify.SignatureConfig](args[0])
		if err != nil {
			return err
		}
		verifier, err := proofverify.NewSignatureVerifier(config)
		if err != nil {
			return err
		}

		expected, err := readProofInput(args[1], protocol.SignaturePublicValuesBytes)
		if err != nil {
			return err
		}
		journal, err := protocol.ParseSignaturePublicValues(expected)
		if err != nil {
			return err
		}
		raw, err := readProofInput(args[2], protocol.SignatureProofArtifactOverhead+int64(config.MaxProofBytes))
		if err != nil {
			return err
		}
		var artifact protocol.ProofArtifact
		if err := protocol.UnmarshalSSZ(&artifact, raw); err != nil {
			return err
		}
		canonical, err := protocol.MarshalSSZ(&artifact)
		if err != nil || !bytes.Equal(raw, canonical) {
			return errors.New("noncanonical signature proof artifact")
		}
		if !bytes.Equal(journal.Bytes(), artifact.PublicValues) {
			return errors.New("artifact differs from requested journal")
		}
		if *retain && *dir == "" {
			return errors.New("--retain requires --network and --datadir")
		}
		if *dir != "" {
			if err := checkInstalledJournal(cmd.Context(), *dir, *network, config.SignatureProfileID, journal, verifier, &artifact, *retain); err != nil {
				return err
			}
		} else if err := verifier.Verify(cmd.Context(), journal, &artifact); err != nil {
			return err
		}
		id, err := artifact.ID()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), id.Hex())
		return err
	})
	return cmd
}

func checkInstalledJournal(ctx context.Context, dir, network string, signatureProfile common.Hash, journal protocol.SignaturePublicValues, verifier protocol.SignatureProofVerifier, artifact *protocol.ProofArtifact, retain bool) error {
	img, err := genesis.BuildApproved(network, "contracts/out")
	if err != nil {
		return err
	}
	n, err := node.OpenNodeContext(ctx, dir, img)
	if err != nil {
		return err
	}
	defer func() { _ = n.Close() }()
	if retain {
		return n.InstallSignatureRange(ctx, signatureProfile, verifier, artifact, nil)
	}
	installed, err := da.InstalledSignatureJournal(ctx, journal.StartHeight, journal.EndHeight, signatureProfile, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain), img.ProfilesAt, n.Records())
	if err != nil {
		return err
	}
	if installed != journal {
		return errors.New("signature journal differs from locally installed history")
	}
	return verifier.Verify(ctx, journal, artifact)
}

func readProofInput(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- local audit input selected by the operator.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("signature proof input exceeds local limit")
	}
	return raw, nil
}
