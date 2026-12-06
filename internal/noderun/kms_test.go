package noderun

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/internal/testsigner"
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
	service := serviceAtGenesis(t, "../../spec/genesis", "")
	image := service.image
	var refuseSign atomic.Bool
	open := func(index uint64, role Role, remote bool) *rolesigner.Signer {
		t.Helper()
		var seed [32]byte
		seed[len(seed)-1] = byte(index + 1)
		key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed[:])
		if err != nil {
			t.Fatal(err)
		}
		cfg := OperatorConfig{
			Algorithm: protocol.MLDSA65Algorithm, PublicKey: key.PublicKey().Bytes(),
			Coinbase: common.Address{2, byte(index)},
		}
		dir := t.TempDir()
		if remote {
			testsigner.ServeKMS(t, key, func(w http.ResponseWriter, action string, _ map[string]any) bool {
				if action != "TrentService.Sign" || !refuseSign.Swap(false) {
					return true
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"__type":"ExpiredTokenException","message":"fixture session expired"}`)
				return false
			})
			cfg.KMSKeyARN = testsigner.KMSKeyARN
		} else {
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
		if signer.Address() != cfg.Coinbase {
			t.Fatal("coinbase differs from the configured execution address")
		}
		authority := service.node.RouteAuthority()
		peer := []byte(service.host.ID())
		now := service.node.Head().Time
		route, err := authority.Sign(t.Context(), signer, index, peer, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := authority.VerifyRoute(route, peer, now); err != nil {
			t.Fatal(err)
		}
		return signer
	}
	validator := open(0, ValidatorRole, true)
	sequencer := open(1, SequencerRole, false)
	parent := service.node.Head()
	clock := nativeSigningClock(parent.Time)
	input := protocol.Input{Coinbase: sequencer.Address(), BidGwei: 30}
	validator.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
		if p == protocol.SelectionSigning && stage == "intent" {
			refuseSign.Store(true)
		}
	}
	if raw, err := service.node.Produce(t.Context(), &clock, validator, sequencer, input); len(raw) != 0 || !errors.Is(err, signing.ErrSigningRefused) {
		t.Fatal("the first Selection must be refused by the KMS service", err)
	}
	validator.OnSigningStage = nil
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
	replica := serviceAtGenesis(t, "../../spec/genesis", "")
	if _, err := replica.node.ReplayBundle(t.Context(), bundle, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := replica.node.Head(); got != final {
		t.Fatal("independent replay diverged")
	}
}
