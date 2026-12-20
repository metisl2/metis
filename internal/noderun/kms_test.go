package noderun

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/internal/testrustack"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

type nativeSigningClock uint64

func (c *nativeSigningClock) Now() uint64 { return uint64(*c) }
func (c *nativeSigningClock) WaitUntil(ctx context.Context, at uint64) error {
	*c = nativeSigningClock(max(c.Now(), at))
	return ctx.Err()
}

func TestKMSOperatorNormalReplay(t *testing.T) {
	testrustack.Configure(t)
	t.Chdir("../..")
	client := testrustack.KMS(t, testrustack.Region)
	arn, public := testrustack.CreateNativeKey(t, client)
	network := rustackValidatorGenesis(t, client, arn, public.Bytes())
	service := serviceAtGenesis(t, network, "")
	image := service.image
	open := func(role Role, identity protocol.RouteIdentity, remote bool) *rolesigner.Signer {
		t.Helper()
		cfg := OperatorConfig{
			Algorithm: protocol.MLDSA65Algorithm,
		}
		dir := t.TempDir()
		if remote {
			cfg.KMSKeyARN, cfg.PublicKey = arn, public.Bytes()
		} else {
			var seed [32]byte
			seed[len(seed)-1] = 2 // development sequencer-a fixture key
			key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed[:])
			if err != nil {
				t.Fatal(err)
			}
			cfg.PublicKey = key.PublicKey().Bytes()
			cfg.KeyFile, cfg.PasswordFile = "key.json", "password"
			if err := os.WriteFile(filepath.Join(dir, cfg.PasswordFile), []byte("test"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := keystore.Save(filepath.Join(dir, cfg.KeyFile), key, []byte("test"), keystore.LightKDFParams()); err != nil {
				t.Fatal(err)
			}
		}
		write := func(cfg OperatorConfig) {
			t.Helper()
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, OperatorConfigFile), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if remote {
			bad := cfg
			bad.PublicKey = append([]byte(nil), cfg.PublicKey...)
			bad.PublicKey[0] ^= 1
			write(bad)
			if signer, err := service.openSigner(t.Context(), dir, role, nil, image); err == nil || signer != nil {
				t.Fatal("bound KMS key did not have to match the configured key")
			}
			bad = cfg
			bad.KeyFile, bad.PasswordFile = "other.json", "other.password"
			write(bad)
			if signer, err := service.openSigner(t.Context(), dir, role, nil, image); err == nil || signer != nil {
				t.Fatal("accepted two backends for one role")
			}
		}
		write(cfg)
		signer, err := service.openSigner(t.Context(), dir, role, nil, image)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = signer.Close() })
		authority := service.node.RouteAuthority()
		peer := []byte(service.host.ID())
		now := service.node.Head().Time
		route, err := authority.Sign(t.Context(), signer, identity, peer, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := authority.VerifyRoute(route, peer, now); err != nil {
			t.Fatal(err)
		}
		return signer
	}
	validator := open(ValidatorRole, protocol.ValidatorRoute(), true)
	sequencer := open(SequencerRole, protocol.SequencerRoute(0), false)
	parent := service.node.Head()
	clock := nativeSigningClock(parent.Time)
	input := protocol.Quote{BidGwei: 30}
	validator.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.SelectionSigning && stage == "intent" {
			if _, err := client.DisableKey(t.Context(), &kms.DisableKeyInput{KeyId: &arn}); err != nil {
				t.Error(err)
			}
		}
	}
	if raw, err := service.node.Produce(t.Context(), &clock, validator, sequencer, input); len(raw) != 0 || !errors.Is(err, signing.ErrSigningRefused) {
		t.Fatal("the first Selection must be refused by the KMS service", err)
	}
	validator.OnSigningStage = nil
	if _, err := client.EnableKey(t.Context(), &kms.EnableKeyInput{KeyId: &arn}); err != nil {
		t.Fatal(err)
	}
	original, _, err := validator.Intent(parent.H+1, protocol.OpenSigning, protocol.FirstAttempt)
	if err != nil {
		t.Fatal(err)
	}
	var openAttempt protocol.Open
	if err := protocol.UnmarshalSSZ(&openAttempt, original); err != nil {
		t.Fatal(err)
	}
	clock = nativeSigningClock(openAttempt.SelectionDeadline + 1)
	if raw, err := service.node.Produce(t.Context(), &clock, validator, sequencer, input); len(raw) != 0 || !errors.Is(err, rolesigner.ErrAttemptClosed) {
		t.Fatal("expired unsigned Selection must close before a new attempt", err)
	}
	data, err := service.node.Produce(t.Context(), &clock, validator, sequencer, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.node.ImportLive(t.Context(), data, clock.Now()); err != nil {
		t.Fatal(err)
	}
	final := service.node.Head()
	if final.H != parent.H+1 || final.E != parent.E+1 {
		t.Fatalf("expected a NORMAL successor: %+v", final)
	}
	bundle, err := service.node.ExportBundle(final.H)
	if err != nil {
		t.Fatal(err)
	}
	replica := serviceAtGenesis(t, network, "")
	if _, err := replica.node.ReplayBundle(t.Context(), bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := replica.node.Head(); got != final {
		t.Fatal("independent replay diverged")
	}
}

func rustackValidatorGenesis(t *testing.T, client *kms.Client, arn string, publicKey []byte) string {
	t.Helper()
	const source = "spec/genesis"
	network := t.TempDir()
	for _, name := range []string{"authority.json", "evidence.json"} {
		data, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(network, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := genesis.ReadManifest(filepath.Join(source, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest.Validator.Key = publicKey
	key := protocol.SigningKey{Algorithm: manifest.Validator.Algorithm, PublicKey: publicKey}
	digest := protocol.ValidatorGenesisProofDigest(protocol.NetworkInstanceID(manifest.Instance), manifest.Validator.Beneficiary, key)
	proof, err := client.Sign(t.Context(), &kms.SignInput{
		KeyId: &arn, Message: digest[:], MessageType: kmstypes.MessageTypeRaw,
		SigningAlgorithm: kmstypes.SigningAlgorithmSpecMlDsaShake256,
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest.Validator.ProofOfPossession = proof.Signature
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(network, "manifest.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	image, err := genesis.Generate(network, developmentArtifacts)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(image.Commitments)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(network, "commitments.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return network
}

func TestOperatorRejectsCoinbase(t *testing.T) {
	for _, raw := range []string{`{"Coinbase":null}`, `{"coinbase":"0x0000000000000000000000000000000000000001"}`} {
		if err := json.Unmarshal([]byte(raw), new(OperatorConfig)); err == nil {
			t.Fatal("accepted obsolete payout configuration")
		}
	}
}
