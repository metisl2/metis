//go:build metis_dev_recovery

package publication

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/protocol"
)

func TestDevelopmentRecoveryApproval(t *testing.T) {
	r := testRoute()
	profile := developmentProfile{Route: r.Identity, ProtocolVersion: 1, HistoryVersion: 1, ProofConfigHash: common.HexToHash("0x6310a9012f0404be5b512c196e2b11917bac7ea60a433482d64c5ade016cc552")}
	t.Setenv("METIS_RECOVERY_APPROVAL", "")
	if got, err := recoveryApproval(r); err != nil || got != nil {
		t.Fatal("build tag granted recovery", err)
	}
	path := filepath.Join(t.TempDir(), "approval.json")
	write := func(profile developmentProfile) {
		t.Helper()
		data, err := json.Marshal(profile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(profile)
	t.Setenv("METIS_RECOVERY_APPROVAL", path)
	got, err := recoveryApproval(r)
	if err != nil || got == nil || got(profile.ProofConfigHash, 1, da.DevelopmentCodecVersion) != observer {
		t.Fatal("isolated approval", err)
	}
	for _, tc := range []struct {
		name    string
		hash    common.Hash
		version protocol.ProtocolVersion
		codec   protocol.DACodecVersion
	}{
		{"different program", word(99), 1, da.DevelopmentCodecVersion},
		{"different version", profile.ProofConfigHash, 2, da.DevelopmentCodecVersion},
		{"different codec", profile.ProofConfigHash, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got(tc.hash, tc.version, tc.codec) != unknownProgram {
				t.Fatal("approved a different program or carrier")
			}
		})
	}
	for name, change := range map[string]func(*Route){
		"network":          func(v *Route) { v.Network[0]++ },
		"address":          func(v *Route) { v.Address[0]++ },
		"instance":         func(v *Route) { v.Instance[0]++ },
		"history instance": func(v *Route) { v.HistoryInstance[0]++ },
		"proxy code":       func(v *Route) { v.ProxyCodeHash[0]++ },
		"registry code":    func(v *Route) { v.RegistryCodeHash[0]++ },
		"registry":         func(v *Route) { v.Registry[0]++ },
		"genesis":          func(v *Route) { v.GenesisHash[0]++ },
	} {
		t.Run(name, func(t *testing.T) {
			other := r
			change(&other)
			if approved, err := recoveryApproval(other); err != nil || approved != nil {
				t.Fatal("approval crossed deployment boundary", err)
			}
		})
	}
	t.Run("signing authorization", func(t *testing.T) {
		signing := profile
		signing.AllowSigning = true
		write(signing)
		approved, err := recoveryApproval(r)
		if err != nil || approved == nil || approved(profile.ProofConfigHash, 1, da.DevelopmentCodecVersion) != signer {
			t.Fatal("signing authorization", err)
		}
	})
	t.Run("wrong historical verifier", func(t *testing.T) {
		other := profile
		other.HistoryVersion++
		write(other)
		if _, err := recoveryApproval(r); err == nil {
			t.Fatal("wrong historical verifier")
		}
	})
}
