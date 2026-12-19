// Package proofverify invokes the signature proof verifier pinned by the local deployment.
package proofverify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

type SignatureConfig struct {
	Executable                          string
	ExecutableSHA256                    common.Hash
	NetworkInstanceID                   common.Hash
	ProtocolVersion                     protocol.ProtocolVersion
	SignatureProofVersion               protocol.SignatureProofVersion
	ProgramID, VerifyingKeyID, FormatID common.Hash
	MaxProofBytes, MaxConcurrent        uint32
	TimeoutMillis                       uint32
}

type SignatureVerifier struct {
	config SignatureConfig
	slots  chan struct{}
}

var _ protocol.SignatureProofVerifier = (*SignatureVerifier)(nil)

func NewSignatureVerifier(config SignatureConfig) (*SignatureVerifier, error) {
	if !filepath.IsAbs(config.Executable) || config.MaxProofBytes == 0 || config.MaxProofBytes > protocol.MaxProofArtifactProofBytes || config.MaxConcurrent == 0 || config.TimeoutMillis == 0 {
		return nil, errors.New("invalid local signature verifier limits or path")
	}
	if config.ProtocolVersion != protocol.ProtocolV1 || config.SignatureProofVersion != protocol.SignatureProofV1 || slices.Contains([]common.Hash{config.ExecutableSHA256, config.NetworkInstanceID, config.ProgramID, config.VerifyingKeyID, config.FormatID}, common.Hash{}) {
		return nil, errors.New("incomplete local signature verifier identity")
	}
	f, err := os.Open(config.Executable)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil, errors.New("verifier must be an executable regular file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return nil, err
	}
	if !bytes.Equal(hash.Sum(nil), config.ExecutableSHA256[:]) {
		return nil, errors.New("signature verifier executable differs from approved digest")
	}
	return &SignatureVerifier{config: config, slots: make(chan struct{}, config.MaxConcurrent)}, nil
}

// Verify invokes a pinned verifier on the exact locally expected journal. The
// executable embeds the approved VK and validates the proof before returning its ID.
func (v *SignatureVerifier) Verify(ctx context.Context, journal protocol.SignaturePublicValues, artifact *protocol.ProofArtifact) error {
	c := v.config
	if journal.NetworkInstanceID != c.NetworkInstanceID || journal.ProtocolVersion != c.ProtocolVersion || journal.SignatureProofVersion != c.SignatureProofVersion || artifact == nil || uint64(len(artifact.Proof)) > uint64(c.MaxProofBytes) {
		return errors.New("signature proof outside local verifier route")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.TimeoutMillis)*time.Millisecond)
	defer cancel()
	select {
	case v.slots <- struct{}{}:
		defer func() { <-v.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if artifact.Kind != protocol.SignatureRangeProof || artifact.ProgramID != c.ProgramID || artifact.VerifyingKeyID != c.VerifyingKeyID || artifact.FormatID != c.FormatID || !bytes.Equal(artifact.PublicValues, journal.Bytes()) {
		return errors.New("artifact differs from expected signature statement or verifier identity")
	}
	id, err := artifact.ID()
	if err != nil {
		return err
	}
	request, err := protocol.MarshalSSZ(artifact)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, c.Executable) // #nosec G204 -- absolute path and executable digest pinned by local config.
	cmd.Stdin = bytes.NewReader(request)
	cmd.Env = []string{}
	cmd.WaitDelay = time.Second
	response := verifierResponse{}
	cmd.Stdout = &response
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("signature verifier: %w", errors.Join(err, ctx.Err()))
	}
	if !bytes.Equal(response.bytes, id[:]) {
		return errors.New("signature verifier did not confirm this artifact")
	}
	return nil
}

type verifierResponse struct{ bytes []byte }

func (r *verifierResponse) Write(p []byte) (int, error) {
	if len(p) > common.HashLength-len(r.bytes) {
		return 0, errors.New("oversized signature verifier response")
	}
	r.bytes = append(r.bytes, p...)
	return len(p), nil
}

// SignatureRoutes is an operator-approved allowlist. A peer may select a
// candidate route but cannot supply verifier settings or executable paths.
type SignatureRoutes []SignatureConfig

func (routes SignatureRoutes) MaxProofBytes() uint32 {
	var limit uint32
	for _, c := range routes {
		limit = max(limit, c.MaxProofBytes)
	}
	return limit
}

type routeKey struct {
	network             common.Hash
	source              protocol.ProtocolVersion
	proof               protocol.SignatureProofVersion
	program, vk, format common.Hash
}

func (c SignatureConfig) key() routeKey {
	return routeKey{c.NetworkInstanceID, c.ProtocolVersion, c.SignatureProofVersion, c.ProgramID, c.VerifyingKeyID, c.FormatID}
}

func proofRoute(j protocol.SignaturePublicValues, a *protocol.ProofArtifact) routeKey {
	return routeKey{j.NetworkInstanceID, j.ProtocolVersion, j.SignatureProofVersion, a.ProgramID, a.VerifyingKeyID, a.FormatID}
}

func (routes SignatureRoutes) Approve(j protocol.SignaturePublicValues, a *protocol.ProofArtifact) error {
	for _, c := range routes {
		if c.key() == proofRoute(j, a) && uint64(len(a.Proof)) <= uint64(c.MaxProofBytes) {
			return nil
		}
	}
	return errors.New("unsupported signature proof route")
}

type Verifiers map[routeKey]*SignatureVerifier

func (routes SignatureRoutes) Open() (Verifiers, error) {
	if len(routes) == 0 {
		return nil, errors.New("empty signature verifier allowlist")
	}
	set := make(Verifiers, len(routes))
	for _, c := range routes {
		if _, ok := set[c.key()]; ok {
			return nil, errors.New("duplicate signature verification route")
		}
		v, err := NewSignatureVerifier(c)
		if err != nil {
			return nil, err
		}
		set[c.key()] = v
	}
	return set, nil
}

func (vs Verifiers) Verify(ctx context.Context, j protocol.SignaturePublicValues, a *protocol.ProofArtifact) error {
	if a != nil {
		if v := vs[proofRoute(j, a)]; v != nil {
			return v.Verify(ctx, j, a)
		}
	}
	return errors.New("unapproved signature verification route")
}
