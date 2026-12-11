package proofverify

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// SignatureFiles verifies the external artifact against the independently
// selected journal. With an installed node it also binds the journal to history.
func SignatureFiles(ctx context.Context, configPath, journalPath, artifactPath, dir, network string, retain bool) (string, error) {
	config, err := jsonfile.Read[SignatureConfig](configPath)
	if err != nil {
		return "", err
	}
	verifier, err := NewSignatureVerifier(config)
	if err != nil {
		return "", err
	}

	expected, err := readProofInput(journalPath, protocol.SignaturePublicValuesBytes)
	if err != nil {
		return "", err
	}
	journal, err := protocol.ParseSignaturePublicValues(expected)
	if err != nil {
		return "", err
	}
	raw, err := readProofInput(artifactPath, protocol.SignatureProofArtifactOverhead+int64(config.MaxProofBytes))
	if err != nil {
		return "", err
	}
	var artifact protocol.ProofArtifact
	if err := protocol.UnmarshalSSZ(&artifact, raw); err != nil {
		return "", err
	}
	canonical, err := protocol.MarshalSSZ(&artifact)
	if err != nil || !bytes.Equal(raw, canonical) {
		return "", errors.New("noncanonical signature proof artifact")
	}
	if !bytes.Equal(journal.Bytes(), artifact.PublicValues) {
		return "", errors.New("artifact differs from requested journal")
	}
	if dir != "" {
		err = checkInstalledJournal(ctx, dir, network, config.SignatureProfileID, journal, verifier, &artifact, retain)
	} else {
		err = verifier.Verify(ctx, journal, &artifact)
	}
	if err != nil {
		return "", err
	}
	id, err := artifact.ID()
	return id.Hex(), err
}

func checkInstalledJournal(ctx context.Context, dir, network string, signatureProfile common.Hash, journal protocol.SignaturePublicValues, verifier protocol.SignatureProofVerifier, artifact *protocol.ProofArtifact, retain bool) error {
	img, err := genesis.BuildApproved(network, "contracts/out")
	if err != nil {
		return err
	}
	if retain {
		n, err := node.OpenNodeContext(ctx, dir, img)
		if err != nil {
			return err
		}
		defer func() { _ = n.Close() }()
		return n.InstallSignatureRange(ctx, signatureProfile, verifier, artifact, nil)
	}
	return node.WithOfflineRecords(dir, img, func(records chainview.Records) error {
		installed, err := da.InstalledSignatureJournal(ctx, journal.StartHeight, journal.EndHeight, signatureProfile, protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain), img.ProfilesAt, records)
		if err != nil {
			return err
		}
		if installed != journal {
			return errors.New("signature journal differs from locally installed history")
		}
		return verifier.Verify(ctx, journal, artifact)
	})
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
