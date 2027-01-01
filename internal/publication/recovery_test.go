package publication

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

func TestRecoveryRequiresSealedFinalizedPublication(t *testing.T) {
	fresh := func() Settlement {
		return Settlement{AcceptedID: word(2), Accepted: checkpoint.VerifiedAccepted{ProofConfigHash: word(3)}, Batches: []Batch{
			{BatchID: word(4), Manifest: da.BatchManifest{StartHeight: 1, EndHeight: 2}, BlobVersionedHashes: []common.Hash{word(5)}, BeaconBlobs: [][]BeaconBlobLocation{{{Timestamp: 1, Index: 2}}}},
		}}
	}
	s := fresh()
	if s.AllowsUnsigned() || s.Finalized() {
		t.Fatal("unverified input")
	}
	e := &Evidence{image: new(genesis.Image), order: []common.Hash{s.AcceptedID}}
	s.finalized = s.verifiedRange(e, unknownProgram)
	if s.AllowsUnsigned() || !s.Finalized() {
		t.Fatal("unapproved program")
	}
	s.finalized = s.verifiedRange(e, observer)
	if got, err := s.FinalizedEvidence(); err != nil || got != e || !s.AllowsUnsigned() {
		t.Fatal("missing authenticated range", err)
	}
	e.ranges = map[common.Hash]*verifiedRange{s.AcceptedID: s.finalized}
	if got, err := Prefix(e.image, []Settlement{s}); err != nil || got != e {
		t.Fatal("missing finalized prefix", err)
	}
	provisional := fresh()
	provisional.safe = provisional.verifiedRange(nil, observer)
	if got, err := provisional.FinalizedEvidence(); err != nil || got != nil || provisional.Finalized() || !provisional.AllowsUnsigned() {
		t.Fatal("Safe crossed finality boundary", err)
	}
	if _, err := Prefix(e.image, []Settlement{provisional}); err == nil {
		t.Fatal("accepted Safe as a finalized prefix")
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored Settlement
	if err := json.Unmarshal(encoded, &restored); err != nil || restored.Finalized() {
		t.Fatal("serialized finality marker", err)
	}
	for name, change := range map[string]func(*Settlement){
		"accepted ID":        func(v *Settlement) { v.AcceptedID[0]++ },
		"historical program": func(v *Settlement) { v.Accepted.ProofConfigHash[0]++ },
		"endpoint":           func(v *Settlement) { v.Accepted.H++ },
		"removed batch":      func(v *Settlement) { v.Batches = nil },
		"batch ID":           func(v *Settlement) { v.Batches[0].BatchID[0]++ },
		"manifest":           func(v *Settlement) { v.Batches[0].Manifest.StartHeight++ },
		"blob":               func(v *Settlement) { v.Batches[0].BlobVersionedHashes[0][0]++ },
		"beacon slot":        func(v *Settlement) { v.Batches[0].BeaconBlobs[0][0].Timestamp++ },
	} {
		t.Run(name, func(t *testing.T) {
			safe := fresh()
			safe.safe = safe.verifiedRange(nil, signer)
			change(&safe)
			if safe.AllowsUnsigned() || safe.Finalized() {
				t.Fatal("mutated Safe inputs retained replay authority")
			}
			v := fresh()
			proof := &Evidence{image: e.image, order: e.order}
			v.finalized = v.verifiedRange(proof, signer)
			proof.ranges = map[common.Hash]*verifiedRange{v.AcceptedID: v.finalized}
			if !v.Finalized() || !v.AllowsUnsigned() {
				t.Fatal("invalid starting publication")
			}
			change(&v)
			if !s.Finalized() {
				t.Error("mutation escaped its test case")
			}
			if got, err := v.FinalizedEvidence(); err == nil || got != nil || v.Finalized() || v.AllowsUnsigned() {
				t.Fatal("mutated range retained finality", err)
			}
			if _, err := Prefix(e.image, []Settlement{v}); err == nil {
				t.Fatal("accepted a modified first range")
			}
		})
	}
}

func testRoute() Route {
	var r Route
	r.Network, r.Instance, r.GenesisHash = word(1), word(2), word(3)
	r.Address, r.Registry = common.Address{1}, common.Address{2}
	r.ProxyCodeHash, r.RegistryCodeHash, r.HistoryInstance = word(4), word(5), word(6)
	r.FromBlock = 1
	r.Rules = checkpoint.ApprovedRules(l1source.Authority{Genesis: r.GenesisHash, Preset: l1source.Minimal})
	return r
}

// Use the independent V1/H1 and V1/H2 config hashes for the same DA codec.
// The local test table exercises release selection only. No receipt, proof or
// finalized publication is supplied by this test.
func TestHistoricalRecoveryPolicies(t *testing.T) {
	type profile struct {
		HistoryVersion protocol.HistoryVersion
		Prefixes       []struct{ ProofConfigHash common.Hash }
	}
	vector, err := jsonfile.Read[struct {
		profile
		SettlementProgram prover.SettlementProgram
		HistoryUpgrade    profile
	}]("../../spec/testvectors/da/settlement-config.json")
	if err != nil || len(vector.Prefixes) == 0 || len(vector.HistoryUpgrade.Prefixes) == 0 {
		t.Fatal("missing historical configuration vector", err)
	}
	route := testRoute()
	t.Setenv("METIS_RECOVERY_APPROVAL", "")
	route.Rules.Versions[vector.HistoryUpgrade.HistoryVersion] = l1source.Mainnet
	release, exists := recoveryReleases[route.Identity]
	if exists {
		t.Fatal("test deployment already approved")
	}
	release.Route = prover.SettlementRoute{
		Network: route.Network, Settlement: route.Instance, Registry: route.Registry,
		HistoryInstance: route.HistoryInstance, Rules: route.Rules, Programs: make(map[common.Hash]prover.ApprovedProgram),
	}
	program := vector.SettlementProgram
	children := make(map[prover.TaskKind]prover.ProgramRoute)
	for _, kind := range []prover.TaskKind{prover.State, prover.DataAvailability, prover.History, prover.PublicSignatureRange} {
		children[kind] = prover.ProgramRoute{ProgramID: word(uint64(kind)), VerifyingKeyID: word(11), FormatID: word(12)}
	}
	for _, p := range []profile{vector.profile, vector.HistoryUpgrade} {
		release.Route.Programs[p.Prefixes[0].ProofConfigHash] = prover.ApprovedProgram{
			HistoryVersion: p.HistoryVersion, SettlementProgram: program,
			Aggregation: prover.ProgramRoute{ProgramID: program.AggregationProgramID, VerifyingKeyID: word(13), FormatID: word(14)},
			Children:    children, Enabled: true,
		}
	}
	old, current := vector.Prefixes[0].ProofConfigHash, vector.HistoryUpgrade.Prefixes[0].ProofConfigHash
	release.Policies = map[common.Hash]programPolicy{old: observer, current: signer}
	// This prefix was observed under the original approvals. A later change
	// only affects checks that reach the first use of the changed program.
	live := ReplayPolicy{route, map[historyProgram]firstUse{
		{old, 1, da.DevelopmentCodecVersion}:     {2, observer},
		{current, 1, da.DevelopmentCodecVersion}: {5, signer},
	}}
	for _, tc := range []struct {
		name           string
		change         func(*recoveryRelease)
		earlier, later programPolicy
		through        uint64
	}{
		{"original", nil, observer, signer, 5},
		{"submissions disabled", func(r *recoveryRelease) {
			for hash, p := range r.Route.Programs {
				p.Enabled = false
				r.Route.Programs[hash] = p
			}
		}, observer, signer, 5},
		{"later withdrawal", func(r *recoveryRelease) { delete(r.Policies, current) }, observer, unknownProgram, 2},
		{"later signer downgrade", func(r *recoveryRelease) { r.Policies[current] = observer }, observer, observer, 2},
		{"earlier withdrawal", func(r *recoveryRelease) { delete(r.Policies, old) }, unknownProgram, signer, 0},
		{"missing program after withdrawal", func(r *recoveryRelease) {
			delete(r.Policies, old)
			delete(r.Route.Programs, current)
		}, unknownProgram, unknownProgram, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := release
			local.Route.Programs = maps.Clone(release.Route.Programs)
			local.Policies = maps.Clone(release.Policies)
			if tc.change != nil {
				tc.change(&local)
			}
			recoveryReleases[route.Identity] = local
			t.Cleanup(func() { delete(recoveryReleases, route.Identity) })
			approve, err := recoveryApproval(route)
			if err != nil || approve == nil {
				t.Fatal("missing historical release table", err)
			}
			for _, h := range []uint64{2, 5} {
				if err := live.Check(h); (err == nil) != (h <= tc.through) {
					t.Errorf("original policy through H%d, last valid endpoint H%d, got %v", h, tc.through, err)
				}
			}
			if got := approve(word(99), 1, da.DevelopmentCodecVersion); got != unknownProgram {
				t.Errorf("unknown program received policy %d", got)
			}
			if got := approve(current, 2, da.DevelopmentCodecVersion); got != unknownProgram {
				t.Errorf("wrong protocol received policy %d", got)
			}
			evidence := new(Evidence)
			for hash, want := range map[common.Hash]programPolicy{old: tc.earlier, current: tc.later} {
				got := approve(hash, 1, da.DevelopmentCodecVersion)
				if got != want {
					t.Errorf("program %s policy %d, want %d", hash, got, want)
				}
				s := Settlement{Accepted: checkpoint.VerifiedAccepted{ProofConfigHash: hash}}
				s.finalized = s.verifiedRange(evidence, got)
				if s.AllowsUnsigned() != (want != unknownProgram) {
					t.Errorf("wrong replay eligibility for %s", hash)
				}
				if hash == old {
					s.Accepted.ProofConfigHash = current
					if s.AllowsUnsigned() {
						t.Fatal("accepted a substituted historical configuration")
					}
				}
			}
		})
	}
}
