package l1source

import (
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/beacon/light/api"
	"github.com/ethereum/go-ethereum/beacon/merkle"
	beaconparams "github.com/ethereum/go-ethereum/beacon/params"
	beacon "github.com/ethereum/go-ethereum/beacon/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestFinalizedInputs(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		edit       func(*Authority, *Evidence)
	}{
		{"unaltered evidence", "", func(*Authority, *Evidence) {}},
		{"normalized state branches", "", func(_ *Authority, e *Evidence) {
			e.Light.Data.Branch = append(proofBranch{{}}, e.Light.Data.Branch...)
			e.Bootstrap.Data.Branch = append(proofBranch{{}}, e.Bootstrap.Data.Branch...)
		}},
		{"independent checkpoint", "wrong trusted light client bootstrap", func(a *Authority, _ *Evidence) { a.LightClient.Checkpoint[0] ^= 1 }},
		{"network", "invalid Beacon finality signature", func(a *Authority, _ *Evidence) { a.BeaconGenesis.Validators[0] ^= 1 }},
		{"execution network", "execution genesis differs from selected Ethereum network", func(a *Authority, _ *Evidence) { a.Genesis[0] ^= 1 }},
		{"historical fork", "wrong trusted light client bootstrap", func(a *Authority, _ *Evidence) { a.LightClient.ForkVersion[0] ^= 1 }},
		{"finality branch", "root mismatch", func(_ *Authority, e *Evidence) { e.Light.Data.Branch[0][0] ^= 1 }},
		{"execution branch", "root mismatch", func(_ *Authority, e *Evidence) { e.Light.Data.Finalized.Branch[0][0] ^= 1 }},
		{"missing signature", "invalid finality signature participation or slot", func(_ *Authority, e *Evidence) { e.Light.Data.Aggregate = nil }},
		{"base fee", "execution header differs from executed finalized payload", func(_ *Authority, e *Evidence) { e.Header.BaseFee.Add(e.Header.BaseFee, big.NewInt(1)) }},
		{"blob input", "execution header differs from executed finalized payload", func(_ *Authority, e *Evidence) { *e.Header.ExcessBlobGas++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := jsonfile.Read[Authority]("../spec/genesis/authority.json")
			if err != nil {
				t.Fatal(err)
			}
			e, err := jsonfile.Read[Evidence]("../spec/genesis/evidence.json")
			if err != nil {
				t.Fatal(err)
			}
			tc.edit(&a, &e)
			anchor, err := Authenticate(a, e)
			if tc.want == "" {
				if err != nil || anchor.Execution != e.Header.Hash() {
					t.Fatal("valid source did not authenticate its execution header", err)
				}
			} else if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCrossPeriodAnchor(t *testing.T) {
	a, err := jsonfile.Read[Authority]("../spec/genesis/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	a.LightClient.Checkpoint = common.HexToHash("0x04da30658a7a2c5eb07c67fa903c91b693ac8b7debafe2519c91949ac3db7e77")
	archive, err := os.ReadFile("../spec/testvectors/committee-transition.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, want string }{
		{"intact", ""},
		{"missing update", "missing serialized sync committee #1"},
		{"wrong next committee proof", "invalid next sync committee proof: root mismatch"},
		{"successor signs transition", "invalid committee update"},
		{"predecessor signs finality", "invalid Beacon finality signature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fixture struct {
				Evidence
				PriorCommitteeFinality  *syncAggregate
				NextCommitteeTransition json.RawMessage
			}
			if err := json.Unmarshal(archive, &fixture); err != nil {
				t.Fatal(err)
			}
			e := fixture.Evidence
			if len(e.Updates) != 1 || e.Bootstrap.Data.Header.Beacon.SyncPeriod() != 0 || e.Light.Data.SignatureSlot != 8193 {
				t.Fatal("wrong period fixture")
			}
			switch tc.name {
			case "missing update":
				e.Updates = nil
			case "predecessor signs finality":
				e.Light.Data.Aggregate = fixture.PriorCommitteeFinality
			case "wrong next committee proof", "successor signs transition":
				var update struct {
					Version string                     `json:"version"`
					Data    map[string]json.RawMessage `json:"data"`
				}
				if err = json.Unmarshal(e.Updates[0], &update); err != nil {
					t.Fatal(err)
				}
				if tc.name == "successor signs transition" {
					update.Data["sync_aggregate"] = fixture.NextCommitteeTransition
				} else {
					const field = "next_sync_committee_branch"
					var branch []common.Hash
					if err = json.Unmarshal(update.Data[field], &branch); err != nil {
						t.Fatal(err)
					}
					branch[0][0] ^= 1
					update.Data[field], err = json.Marshal(branch)
					if err != nil {
						t.Fatal(err)
					}
				}
				e.Updates[0], err = json.Marshal(update)
				if err != nil {
					t.Fatal(err)
				}

			}
			got, err := Authenticate(a, e)
			if tc.want != "" {
				if err == nil || err.Error() != tc.want {
					t.Fatalf("got %v want %s", err, tc.want)
				}
				return
			}
			if err != nil || got.Execution != common.HexToHash("0xb5fbcb3878135e53cc556ee8fd94ed7a5bde78caf13838cc1602ddbde8ca0e38") {
				t.Fatal("finalized execution anchor", got.Execution, err)
			}
		})
	}
}

func TestGloasInheritedExecution(t *testing.T) {
	f, err := os.Open("../spec/testvectors/gloas-inherit.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var v struct {
		Evidence
		Authority                                  Authority
		Parent, Child, Upgraded, ExecutionConflict json.RawMessage
		ConflictingHeader                          *types.Header
		WrongDomain                                *syncAggregate
	}
	if err = json.NewDecoder(f).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(v.Parent, &v.Light); err != nil {
		t.Fatal(err)
	}
	parent, err := Authenticate(v.Authority, v.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	if parent.ForkVersion != developmentFuluVersion {
		t.Fatal("attested fork overrode the finalized fork")
	}
	// The serving node may label the last legacy container with its new
	// response version. It has no publishable fact, even with full participation.
	stale := v.Evidence
	stale.Light.Version = gloas
	if _, err := Authenticate(v.Authority, stale); err == nil {
		t.Fatal("accepted mislabeled cached evidence")
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encoder := json.NewEncoder(w)
		switch r.URL.Path {
		case "/eth/v1/beacon/light_client/bootstrap/" + v.Authority.LightClient.Checkpoint.Hex():
			if err := encoder.Encode(stale.Bootstrap); err != nil {
				t.Error(err)
			}
		case "/eth/v1/beacon/light_client/finality_update":
			if err := encoder.Encode(stale.Light); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected request for cached observation: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	source := Reference{BeaconURL: api.URL, ExecutionURL: api.URL}
	if h, _, err := source.Collect(t.Context(), v.Authority, parent); err == nil || err.Error() != "invalid Gloas execution proof" || h != nil {
		t.Fatalf("mislabeled finality response must be rejected: %v", err)
	}
	activation := *v.Authority.Chain.AmsterdamTime
	*v.Authority.Chain.AmsterdamTime++
	if _, err = Authenticate(v.Authority, v.Evidence); err == nil {
		t.Fatal("accepted mismatched CL/EL activation")
	}
	*v.Authority.Chain.AmsterdamTime = activation
	v.Light.Data.Aggregate = v.WrongDomain
	if _, err = Authenticate(v.Authority, v.Evidence); err == nil {
		t.Fatal("accepted pre-fork signing domain across skipped slots")
	}
	// Decode into a fresh container: the Gloas wire header has no payload field.
	var upgraded Candidate
	if err = json.Unmarshal(v.Upgraded, &upgraded.Light); err != nil {
		t.Fatal(err)
	}
	upgraded.Header = v.Header
	check := v.Evidence
	check.Candidate = upgraded
	got, err := Authenticate(v.Authority, check)
	if err != nil || got.Execution != parent.Execution || got.Finality != parent.Finality || got.Observation != parent.Observation || got.ForkVersion != parent.ForkVersion {
		t.Fatal("Gloas container carrying Fulu headers", err)
	}
	var h History
	h.Evidence.ExecutionGenesis = v.ExecutionGenesis
	h.Evidence.Header = v.Header
	h.Evidence.Bootstrap = v.Bootstrap
	if err = json.Unmarshal(v.Child, &h.Evidence.Light); err != nil {
		t.Fatal(err)
	}
	observed, err := h.Successor(v.Authority, parent)
	if !errors.Is(err, ErrNotSuccessor) || observed.Execution != parent.Execution || observed.ForkVersion != developmentGloasVersion || observed.BeaconSlot <= parent.BeaconSlot {
		t.Fatalf("expected verified non-advancing execution: %v", err)
	}
	wrong := parent
	wrong.Finality[0] ^= 1
	if _, err = h.Successor(v.Authority, wrong); err == nil || errors.Is(err, ErrNotSuccessor) || errors.Is(err, ErrFinalityConflict) {
		t.Fatalf("incomplete ancestry: %v", err)
	}
	wrong = parent
	wrong.Execution[0] ^= 1
	if _, err = h.Successor(v.Authority, wrong); !errors.Is(err, ErrFinalityConflict) {
		t.Fatalf("same-height conflict: %v", err)
	}
	elFork := h
	if err := json.Unmarshal(v.ExecutionConflict, &elFork.Evidence.Light); err != nil {
		t.Fatal(err)
	}
	if _, err := elFork.Successor(v.Authority, parent); err == nil || errors.Is(err, ErrFinalityConflict) {
		t.Fatal("unproved conflicting EL header must only reject", err)
	}
	elFork.Evidence.Header = v.ConflictingHeader
	if _, err := elFork.Successor(v.Authority, parent); !errors.Is(err, ErrFinalityConflict) {
		t.Fatal("signed same-height different execution hash must halt", err)
	}
	h.Evidence.Light.Data.Finalized.ExecutionBlockHash = &wrong.Execution
	if _, err = h.Successor(v.Authority, parent); err == nil || errors.Is(err, ErrNotSuccessor) || errors.Is(err, ErrFinalityConflict) {
		t.Fatalf("unproved execution hash: %v", err)
	}
}

func TestGloasCapture(t *testing.T) {
	dir := os.Getenv("METIS_REPLAY_HISTORY_DIR")
	if dir == "" {
		t.Skip("requires the timed-fork capture")
	}
	a, err := jsonfile.Read[Authority](filepath.Join(dir, "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	base, err := jsonfile.Read[Evidence](filepath.Join(dir, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	parent, err := Authenticate(a, base)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		fork string
	}{
		{"transition.history.json", fulu}, {"1.history.json", gloas}, {"2.history.json", gloas},
	} {
		h, err := jsonfile.Read[History](filepath.Join(dir, tc.name))
		if err != nil {
			t.Fatal(err)
		}
		endpoint, err := h.Successor(a, parent)
		if err != nil || h.Evidence.Light.Version != gloas || a.fork(endpoint.BeaconSlot) != tc.fork {
			t.Fatalf("%s: wrong transition endpoint: %v", tc.name, err)
		}
		if tc.name == "1.history.json" {
			parent = endpoint
		}
		if tc.name == "2.history.json" {
			if !a.Chain.IsAmsterdam(h.Evidence.Header.Number, h.Evidence.Header.Time) {
				t.Fatal("missing executed Amsterdam block")
			}
			type payloadBid struct {
				Slot   uint64      `json:"slot,string"`
				Block  common.Hash `json:"block_hash"`
				Parent common.Hash `json:"parent_block_hash"`
			}
			bid, err := jsonfile.Read[payloadBid](filepath.Join(dir, "bid.json"))
			if err != nil || bid.Slot != endpoint.BeaconSlot || bid.Parent != endpoint.Execution || bid.Block == bid.Parent || bid.Block == (common.Hash{}) {
				t.Fatalf("wrong bid association: %v", err)
			}
			selected := h.Evidence.Light.Data.Finalized.ExecutionBlockHash
			h.Evidence.Light.Data.Finalized.ExecutionBlockHash = &bid.Block
			if _, err = Authenticate(a, h.Evidence); err == nil {
				t.Fatal("accepted the bid's proposed block")
			}
			h.Evidence.Light.Data.Finalized.ExecutionBlockHash = selected
		}
		h.Evidence.Light.Data.Finalized.Branch[0][0] ^= 1
		if _, err := Authenticate(a, h.Evidence); err == nil {
			t.Fatal("accepted incorrect execution branch", tc.name)
		}
	}
}

func TestNonzeroGenesisFinalityLeaf(t *testing.T) {
	const dir = "../spec/testvectors/checkpoint-history/window/"
	a, err := jsonfile.Read[Authority](dir + "source/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(dir + "rejected-committee.json")
	if err != nil {
		t.Fatal(err)
	}
	var e Evidence
	if err = json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	if len(e.Updates) != 1 {
		t.Fatal("expected period 0 update")
	}
	var u api.CommitteeUpdate
	if err = json.Unmarshal(e.Updates[0], &u); err != nil {
		t.Fatal(err)
	}
	fin := u.Update.FinalizedHeader
	h := u.Update.AttestedHeader.Header
	if fin == nil || fin.Slot != 0 || *fin == (beacon.Header{}) || h.Slot != 56 {
		t.Fatal("expected populated genesis header from slot 56 update")
	}
	branch := u.Update.FinalityBranch
	fuluFinalizedRoot := beaconparams.StateIndexFinalBlock(fulu)
	if err := merkle.VerifyNormalizedProof(h.StateRoot, fuluFinalizedRoot, branch, merkle.Value{}); err != nil {
		t.Fatalf("zero checkpoint leaf: %v", err)
	}
	if err := merkle.VerifyNormalizedProof(h.StateRoot, fuluFinalizedRoot, branch, merkle.Value(fin.Hash())); err == nil {
		t.Fatal("returned genesis header matches zero checkpoint")
	}
	if _, err := Authenticate(a, e); err == nil || err.Error() != "invalid finalized header proof: root mismatch" {
		t.Fatalf("unexpected collector result: %v", err)
	}
}

func TestPrysmPeriodZeroCommittee(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/checkpoint-history/prysm-committee.json")
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Authority Authority
		Evidence  Evidence
		Update    json.RawMessage
	}
	if err := json.Unmarshal(raw, &sample); err != nil {
		t.Fatal(err)
	}
	a := sample.Authority
	anchor, err := Authenticate(a, sample.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	if anchor.BeaconSlot != 64 || a.LightClient.Checkpoint != anchor.Finality {
		t.Fatal("expected the independently confirmed slot 64 checkpoint")
	}
	cfg := &beaconparams.ChainConfig{GenesisTime: a.BeaconGenesis.Time, GenesisValidatorsRoot: a.BeaconGenesis.Validators}
	cfg.AddFork("FULU", a.FuluEpoch, a.LightClient.ForkVersion)
	cfg.AddFork("GLOAS", a.GloasEpoch, a.LightClient.GloasVersion)
	if _, err := a.nextCommittee(cfg, sample.Evidence.Bootstrap.Data.Committee, sample.Update, 0, 129); err != nil {
		t.Fatal(err)
	}
}

func TestPrysmPeriodOneFinality(t *testing.T) {
	for _, tc := range []struct {
		path, checkpoint string
		slot             uint64
		preset           Preset
	}{
		{"prysm-period-one.json", "0x3956e3466c246e27ca52cc89f67d56f819414733d4eaade06cec05f4123bbaed", 64, Mainnet},
		{"minimal/period-one.json", "0x042fd1851ee5a644dae32e2d1b4ba367e1567f6ec50b5838ece8b8d4c6ba7b2f", 32, Minimal},
	} {
		t.Run(string(tc.preset), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("../spec/testvectors/checkpoint-history", tc.path))
			if err != nil {
				t.Fatal(err)
			}
			var sample struct {
				Authority Authority
				Evidence  Evidence
				Reference struct {
					BeaconRoot      common.Hash
					BeaconSlot      uint64
					ExecutionHash   common.Hash
					ExecutionNumber uint64
				}
			}
			if err := json.Unmarshal(raw, &sample); err != nil {
				t.Fatal(err)
			}
			e := sample.Evidence
			if sample.Authority.LightClient.Checkpoint != common.HexToHash(tc.checkpoint) ||
				e.Bootstrap.Data.Header.Beacon.Slot != tc.slot || len(e.Updates) != 1 ||
				tc.preset.period(e.Light.Data.SignatureSlot) != 1 || tc.preset.period(e.Light.Data.Attested.Beacon.Slot) != 1 || tc.preset.period(e.Light.Data.Finalized.Beacon.Slot) != 1 {
				t.Fatal("expected the original Fulu checkpoint and a period 1 finality update")
			}
			anchor, err := Authenticate(sample.Authority, e)
			if err != nil {
				t.Fatal(err)
			}
			ref := sample.Reference
			if anchor.Finality != ref.BeaconRoot || anchor.BeaconSlot != ref.BeaconSlot || anchor.Execution != ref.ExecutionHash || anchor.Number != ref.ExecutionNumber {
				t.Fatalf("anchor differs from reference CL/EL: %+v", anchor)
			}
			other := sample.Authority
			if tc.preset == Minimal {
				other.Preset = Mainnet
			} else {
				other.Preset = Minimal
			}
			if _, err := Authenticate(other, e); err == nil {
				t.Fatal("accepted mismatched preset")
			}

			e.Updates = nil
			if _, err := Authenticate(sample.Authority, e); err == nil || err.Error() != "missing serialized sync committee #1" {
				t.Fatalf("missing period 0 transition: %v", err)
			}
		})
	}
}

func TestMinimalQuorum(t *testing.T) {
	for _, tc := range []struct {
		last byte
		want bool
	}{{0x1f, false}, {0x3f, true}} {
		s := syncAggregate{Signers: []byte{0xff, 0xff, tc.last, 0}}
		if s.quorum(Minimal) != tc.want || s.quorum(Mainnet) {
			t.Fatalf("wrong quorum for %x", s.Signers)
		}
	}
}
