package noderun

import (
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestAnchorDurationsJSON(t *testing.T) {
	for _, field := range []string{"L1AnchorMaturity", "L1AnchorMinPublishInterval"} {
		for _, tc := range []struct {
			name, value string
			invalid     bool
		}{
			{"omitted", "", false},
			{"positive", `"5s"`, false},
			{"empty", `""`, true},
			{"null", "null", true},
			{"number", "5", true},
		} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				input := "{}"
				if tc.value != "" {
					input = `{"` + field + `":` + tc.value + "}"
				}
				path := filepath.Join(t.TempDir(), OperatorConfigFile)
				if err := os.WriteFile(path, []byte(input), 0600); err != nil {
					t.Fatal(err)
				}
				cfg, err := jsonfile.Read[OperatorConfig](path)
				for _, role := range []Role{ValidatorRole, SequencerRole} {
					got := err
					if got == nil {
						_, _, got = cfg.l1Policy(role)
					}
					wantErr := tc.invalid || role == SequencerRole && tc.value != ""
					if (got != nil) != wantErr {
						t.Errorf("%s %s: got %v, want error %t", role, input, got, wantErr)
					}
				}
			})
		}
	}
}

func TestAnchorIntervalBySlotDuration(t *testing.T) {
	for _, tc := range []struct {
		slotSeconds uint64
		want        time.Duration
	}{
		{2, 17*time.Minute + 4*time.Second},
		{3, 25*time.Minute + 36*time.Second},
		{12, time.Hour + 42*time.Minute + 24*time.Second},
	} {
		if got := maxAnchorPublishInterval(tc.slotSeconds); got != tc.want {
			t.Errorf("%ds slots: got %s, want %s", tc.slotSeconds, got, tc.want)
		}
	}
}

func TestSignerPublicationLimit(t *testing.T) {
	s := serviceAtGenesis(t, testGenesis, "")
	for _, tc := range []struct {
		interval anchorDuration
		invalid  bool
	}{
		{"15m", false},
		{"25m36s", false},
		{"25m36.000000001s", true},
		{"6h", true},
	} {
		t.Run(string(tc.interval), func(t *testing.T) {
			cfg := OperatorConfig{L1AnchorMinPublishInterval: tc.interval, L1HistoryRetention: "1h"}
			_, err := s.configureL1Signer(cfg, ValidatorRole, nil, s.image)
			if (err != nil) != tc.invalid || err != nil && !strings.Contains(err.Error(), "L1AnchorMinPublishInterval") {
				t.Fatalf("3s slots, interval %s: %v, want rejection %t", tc.interval, err, tc.invalid)
			}
		})
	}
}

func TestOperatorRotationJournal(t *testing.T) {
	s := serviceAtGenesis(t, testGenesis, "")
	dir := s.dataDir
	passwordFile := "operator.password"
	password := []byte("test")
	if err := os.WriteFile(filepath.Join(dir, passwordFile), password, 0600); err != nil {
		t.Fatal(err)
	}
	keyConfig := func(keyFile string, seedByte byte) OperatorConfig {
		t.Helper()
		seed := [32]byte{seedByte}
		key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed[:])
		if err != nil {
			t.Fatal(err)
		}
		if err := keystore.Save(filepath.Join(dir, keyFile), key, password, keystore.LightKDFParams()); err != nil {
			t.Fatal(err)
		}
		return OperatorConfig{Algorithm: protocol.MLDSA65Algorithm, PublicKey: key.PublicKey().Bytes(), KeyFile: keyFile, PasswordFile: passwordFile}
	}
	old := keyConfig("operator.key", 1)
	successor := keyConfig("successor.key", 2)
	const successorJournal = "signer-successor"
	if err := os.Mkdir(filepath.Join(dir, successorJournal), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		key     OperatorConfig
		journal string
		wantErr error
	}{
		{name: "bind original journal", key: old},
		{name: "reject successor in original journal", key: successor, wantErr: storage.ErrConflictingSigningIntent},
		{name: "bind successor journal", key: successor, journal: successorJournal},
		{name: "reopen successor journal", key: successor, journal: filepath.Join(dir, successorJournal)},
		{name: "reject missing configured journal", key: successor, journal: "signer-missing", wantErr: os.ErrNotExist},
		{name: "reject original key in successor journal", key: old, journal: successorJournal, wantErr: storage.ErrConflictingSigningIntent},
		{name: "keep original binding after rotation", key: successor, wantErr: storage.ErrConflictingSigningIntent},
		{name: "reopen original journal", key: old},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.key
			cfg.SignerJournal = tc.journal
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, OperatorConfigFile), data, 0600); err != nil {
				t.Fatal(err)
			}
			op, err := s.openSigner(t.Context(), dir, SequencerRole, nil, s.image)
			if op != nil {
				t.Cleanup(func() {
					if err := op.Close(); err != nil {
						t.Error(err)
					}
				})
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("open signer error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestSignatureMaintenanceRequiresConfiguredJournal(t *testing.T) {
	s := &service{dataDir: t.TempDir()}
	if err := s.checkSignatureDuties(da.RecoveryCoverage{}); err != nil {
		t.Fatal(err)
	}
	const journal = "signer-successor"
	config, err := json.Marshal(OperatorConfig{SignerJournal: journal})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dataDir, OperatorConfigFile), config, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.checkSignatureDuties(da.RecoveryCoverage{}); err == nil || !strings.Contains(err.Error(), "offline signer journal requires duty reconciliation") {
		t.Fatalf("signature maintenance must stop when the configured journal is unavailable: %v", err)
	}
	if err := os.Mkdir(filepath.Join(s.dataDir, journal), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.checkSignatureDuties(da.RecoveryCoverage{}); err == nil || !strings.Contains(err.Error(), "offline signer journal requires duty reconciliation") {
		t.Fatalf("signature maintenance must stop for an offline operator: %v", err)
	}
}
