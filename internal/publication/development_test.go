//go:build metis_dev_recovery

package publication

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/prover"
)

func TestDevelopmentRecoveryApproval(t *testing.T) {
	r := testRoute()
	profile := developmentProfile{Route: r.Identity, ProtocolVersion: 1, HistoryVersion: 1, ProofConfigHash: common.HexToHash("0x6310a9012f0404be5b512c196e2b11917bac7ea60a433482d64c5ade016cc552")}
	t.Setenv("METIS_RECOVERY_APPROVAL", "")
	if got, err := recoveryApproval(r); err != nil || got != nil {
		t.Fatal("build tag granted recovery", err)
	}
	path := filepath.Join(t.TempDir(), "approval.json")
	write := func() {
		data, err := json.Marshal(profile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	t.Setenv("METIS_RECOVERY_APPROVAL", path)
	got, err := recoveryApproval(r)
	if err != nil || got == nil || got(profile.ProofConfigHash, 1, da.DevelopmentCodecVersion) != recoverFromDA {
		t.Fatal("isolated approval", err)
	}
	if got(word(99), 1, da.DevelopmentCodecVersion) != unknownProgram || got(profile.ProofConfigHash, 2, da.DevelopmentCodecVersion) != unknownProgram || got(profile.ProofConfigHash, 1, 2) != unknownProgram {
		t.Fatal("wrong program or carrier")
	}
	for _, change := range []func(*Route){
		func(v *Route) { v.Network[0]++ }, func(v *Route) { v.Address[0]++ },
		func(v *Route) { v.Instance[0]++ }, func(v *Route) { v.HistoryInstance[0]++ },
		func(v *Route) { v.ProxyCodeHash[0]++ }, func(v *Route) { v.RegistryCodeHash[0]++ },
		func(v *Route) { v.Registry[0]++ }, func(v *Route) { v.GenesisHash[0]++ },
	} {
		other := r
		change(&other)
		if got, err := recoveryApproval(other); err != nil || got != nil {
			t.Fatal("approval crossed deployment boundary", err)
		}
	}
	for _, require := range []bool{true, false} {
		for _, penalty := range []bool{true, false} {
			profile.RequireNative, profile.ProveInvalidPayload = require, penalty
			write()
			approve, err := recoveryApproval(r)
			if err != nil || approve == nil {
				t.Fatal(err)
			}
			current := approve(profile.ProofConfigHash, 1, da.DevelopmentCodecVersion)
			if (current.history() == requireNative) != require || (current&proveInvalidPayload != 0) != penalty {
				t.Fatal("independent program capabilities", current)
			}
		}
	}
	profile.RequireNative = true
	write()
	got, err = recoveryApproval(r)
	if err != nil || got == nil || got(profile.ProofConfigHash, 1, da.DevelopmentCodecVersion) != requireNative || got(word(99), 1, da.DevelopmentCodecVersion) != unknownProgram {
		t.Fatal("historical native policy", err)
	}
	profile.RequireNative = false
	native, err := prover.DevelopmentNativeProfile(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	profile.NativeProofConfigHash = &native
	write()
	got, err = recoveryApproval(r)
	if err != nil || got == nil || got(native, 1, da.DevelopmentCodecVersion) != requireNative || got(profile.ProofConfigHash, 1, da.DevelopmentCodecVersion) != recoverFromDA || got(native, 2, da.DevelopmentCodecVersion) != unknownProgram || got(native, 1, 2) != unknownProgram {
		t.Fatal("distinct development programs", err)
	}
	native[0]++
	write()
	if got, err := recoveryApproval(r); err == nil || got != nil {
		t.Fatal("unrecognized historical development program", err)
	}
	profile.NativeProofConfigHash = nil
	profile.ProofConfigHash[0]++
	write()
	if got, err := recoveryApproval(r); err == nil || got != nil {
		t.Fatal("arbitrary profile accepted", err)
	}
}
