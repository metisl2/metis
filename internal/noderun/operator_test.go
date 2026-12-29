package noderun

import (
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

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
	if err := s.checkSignatureDuties(da.RecoveryCoverage{}, s.retention.SignatureHistory); err != nil {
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
	if err := s.checkSignatureDuties(da.RecoveryCoverage{}, s.retention.SignatureHistory); err == nil || !strings.Contains(err.Error(), "offline signer journal requires duty reconciliation") {
		t.Fatalf("signature maintenance must stop when the configured journal is unavailable: %v", err)
	}
	if err := os.Mkdir(filepath.Join(s.dataDir, journal), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.checkSignatureDuties(da.RecoveryCoverage{}, s.retention.SignatureHistory); err == nil || !strings.Contains(err.Error(), "offline signer journal requires duty reconciliation") {
		t.Fatalf("signature maintenance must stop for an offline operator: %v", err)
	}
}
