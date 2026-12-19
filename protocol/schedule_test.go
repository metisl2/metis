package protocol

import (
	"encoding/json"
	"math"
	"os"
	"slices"
	"testing"
)

func TestProtocolSchedule(t *testing.T) {
	var v struct {
		InitialProtocolVersion ProtocolVersion
		GenesisTime            uint64
		Upgrades               []ProtocolUpgrade
		Queries                []struct {
			Time, Next uint64
			Version    ProtocolVersion
		}
	}
	raw, err := os.ReadFile("../spec/testvectors/protocol-schedule.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	s, err := NewSchedule(v.InitialProtocolVersion, v.GenesisTime, v.Upgrades)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range v.Queries {
		next, ok := s.NextUpgrade(q.Time)
		if s.VersionAt(q.Time) != q.Version || ok != (q.Next != 0) || next.Timestamp != q.Next {
			t.Fatalf("incorrect boundary at %d", q.Time)
		}
		if _, err := s.RequireVersion(q.Time); (err == nil) != (q.Version == 1) {
			t.Fatalf("wrong capability at %d: %v", q.Time, err)
		}
	}
	for _, c := range []struct {
		a, b uint64
		want []ProtocolUpgrade
	}{
		{990, 1100, v.Upgrades}, {1000, 1100, v.Upgrades[1:]}, {1000, 1000, nil}, {999, 1000, v.Upgrades[:1]}, {1100, math.MaxUint64, nil},
	} {
		got, err := s.UpgradesBetween(c.a, c.b)
		if err != nil || !slices.Equal(c.want, got) {
			t.Fatalf("(%d,%d] got %v %v", c.a, c.b, got, err)
		}
	}
	if _, err := s.UpgradesBetween(1000, 999); err == nil {
		t.Fatal("reversed interval")
	}
	for _, bad := range [][]ProtocolUpgrade{{{990, 2}}, {{1000, 0}}, {{1000, 3}}, {{1000, 2}, {1000, 3}}, {{1000, 2}, {999, 3}}, {{1000, 2}, {1100, 2}}, {{1000, 2}, {1100, 1}}} {
		if _, err := NewSchedule(1, 990, bad); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	prior, _ := NewSchedule(1, 990, v.Upgrades[:1])
	changed, _ := NewSchedule(1, 990, []ProtocolUpgrade{{1001, 2}})
	if s.CheckExtension(prior, 1098) != nil || s.CheckExtension(prior, 1099) == nil || s.CheckExtension(prior, math.MaxUint64) == nil || prior.CheckExtension(s, 999) == nil || s.CheckExtension(changed, 999) == nil || s.CheckExtension(prior, 1100) == nil {
		t.Fatal("invalid schedule extension decision")
	}
	last, err := NewSchedule(1, 0, []ProtocolUpgrade{{math.MaxUint64, 2}})
	if err != nil || last.VersionAt(math.MaxUint64) != 2 {
		t.Fatal("final second", err)
	}
}

func TestDirectUpgradeAndRetirement(t *testing.T) {
	v3 := V1Rules()
	v3.Enrollment = NoNewBindings()
	plan, err := NewSchedule(1, 990, []ProtocolUpgrade{{1000, 3}}, RuleTransition{1, 3, v3})
	if err != nil {
		t.Fatal(err)
	}
	at, err := ExecutionTime(999, 999)
	if err != nil || at != 1000 || plan.VersionAt(at) != 3 {
		t.Fatal(at, err)
	}
	if !plan.Rules(3).Signing.Allows(1) || plan.Rules(3).Enrollment.Allows(1) || !plan.Rules(1).Enrollment.Allows(1) {
		t.Fatal("role signing and enrollment conflated")
	}
	if _, err = ExecutionTime(math.MaxUint64, 1000); err == nil {
		t.Fatal("execution time wrapped")
	}
}
