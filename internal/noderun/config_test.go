package noderun

import (
	"strings"
	"testing"
	"time"
)

func TestHistoryRetentionMode(t *testing.T) {
	zero := uint64(0)
	for _, tc := range []struct {
		name          string
		history       HistoryConfig
		mode          string
		witness, logs uint64
	}{
		{"member default", HistoryConfig{}, "archive", 0, 0},
		{"explicit archive", HistoryConfig{Mode: "archive"}, "archive", 0, 0},
		{"full defaults", HistoryConfig{Mode: "full"}, "full", 1024, 65536},
		{"full with explicit zero", HistoryConfig{Mode: "full", Witness: &zero, Logs: &zero}, "full", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{History: tc.history}
			got, err := cfg.retention()
			if err != nil || got.Mode != tc.mode || got.SignatureHistory != 1024 || got.Witness != tc.witness || got.Logs != tc.logs {
				t.Fatalf("retention=%+v, want %s with %d Witness heights and %d log heights: %v",
					got, tc.mode, tc.witness, tc.logs, err)
			}
		})
	}
}

func TestGatewayFullRetention(t *testing.T) {
	for _, public := range []bool{false, true} {
		cfg := MemberConfig{Role: GatewayRole, Public: public, History: HistoryConfig{Mode: HistoryFull}}
		got, err := cfg.retention()
		if err != nil || got.Mode != HistoryFull || got.Witness != 1024 || got.CLState != 2048 || got.State != 1024 {
			t.Fatalf("public=%t retention=%+v, error %v", public, got, err)
		}
	}
}

func TestSigningMemberFullRetention(t *testing.T) {
	zero, one := uint64(0), uint64(1)
	for _, role := range []Role{ValidatorRole, SequencerRole} {
		for _, tc := range []struct {
			name    string
			history HistoryConfig
			witness uint64
			reject  bool
		}{
			{name: "defaults", history: HistoryConfig{Mode: HistoryFull}, witness: 1024},
			{name: "bounded witness", history: HistoryConfig{Mode: HistoryFull, Witness: &one}, witness: 1},
			{name: "no eviction", history: HistoryConfig{Mode: HistoryFull, Witness: &zero, CLState: &zero, State: &zero}},
			{name: "state rotation", history: HistoryConfig{Mode: HistoryFull, CLState: &one, State: &one}, reject: true},
		} {
			t.Run(string(role)+"/"+tc.name, func(t *testing.T) {
				cfg := MemberConfig{History: tc.history, Role: role}
				got, err := cfg.retention()
				if tc.reject {
					if err == nil || !strings.Contains(err.Error(), "complete CL/EL state retention") {
						t.Fatalf("state rotation accepted for signer: %v", err)
					}
					return
				}
				if err != nil || got.Mode != HistoryFull || got.Witness != tc.witness || got.CLState != 0 || got.State != 0 {
					t.Fatalf("invalid signing retention: %+v, %v", got, err)
				}
			})
		}
	}
}

func TestOperatorL1Policy(t *testing.T) {
	const defaultRetention = 336 * time.Hour
	for _, tc := range []struct {
		name                string
		role                Role
		config              OperatorConfig
		maturity, retention time.Duration
		wantError           string
	}{
		{name: "validator defaults", role: ValidatorRole, maturity: 60 * time.Second, retention: defaultRetention},
		{name: "sequencer defaults", role: SequencerRole, maturity: 60 * time.Second, retention: defaultRetention},
		{name: "CI duration", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "10s"}, maturity: 10 * time.Second, retention: defaultRetention},
		{name: "retention follows local maturity", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "10s", L1HistoryRetention: "11s"}, maturity: 10 * time.Second, retention: 11 * time.Second},
		{name: "disabled retention", role: ValidatorRole, config: OperatorConfig{L1HistoryRetention: "0"}, maturity: 60 * time.Second},
		{name: "invalid duration", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "ten"}, wantError: "L1AnchorMaturity must be a positive duration"},
		{name: "zero duration", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "0s"}, wantError: "L1AnchorMaturity must be a positive duration"},
		{name: "negative duration", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "-10s"}, wantError: "L1AnchorMaturity must be a positive duration"},
		{name: "validator setting on sequencer", role: SequencerRole, config: OperatorConfig{L1AnchorMaturity: "10s"}, wantError: "only supported on the Validator"},
		{name: "retention equals maturity", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "10s", L1HistoryRetention: "10s"}, wantError: "greater than 10s"},
		{name: "maturity beyond default retention", role: ValidatorRole, config: OperatorConfig{L1AnchorMaturity: "400h"}, wantError: "greater than 400h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maturity, retention, err := tc.config.l1Policy(tc.role)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil || maturity != tc.maturity || retention != tc.retention {
				t.Fatalf("maturity=%s retention=%s err=%v, want %s and %s", maturity, retention, err, tc.maturity, tc.retention)
			}
		})
	}
}
