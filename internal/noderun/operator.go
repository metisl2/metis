package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

const (
	OperatorConfigFile   = "operator.json"
	defaultSignerJournal = "signer"
)

// Missing fields keep the zero value. Explicit null or empty strings must
// not turn into omitted Validator settings during JSON decoding.
type anchorDuration string

func (d *anchorDuration) UnmarshalJSON(raw []byte) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	if value == "" {
		return errors.New("explicit L1 Anchor settings require a non-empty duration string")
	}
	*d = anchorDuration(value)
	return nil
}

type OperatorConfig struct {
	L1AnchorMaturity           anchorDuration `json:",omitempty"`
	L1AnchorMinPublishInterval anchorDuration `json:",omitempty"`
	L1HistoryRetention         string         `json:",omitempty"`
	Algorithm                  uint16
	PublicKey                  hexutil.Bytes
	KeyFile                    string `json:",omitempty"`
	PasswordFile               string `json:",omitempty"`
	KMSKeyARN                  string `json:",omitempty"`
	SignerJournal              string `json:",omitempty"`
}

func (cfg *OperatorConfig) UnmarshalJSON(data []byte) error {
	type config OperatorConfig
	fields := struct {
		*config
		Coinbase json.RawMessage
	}{config: (*config)(cfg)}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields.Coinbase != nil {
		return errors.New("remove Coinbase from operator.json: ConfigurePayout controls the sequencer beneficiary")
	}
	return nil
}

func operatorPath(dir, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}

func (cfg OperatorConfig) journalPath(dir string) string {
	if cfg.SignerJournal == "" {
		return filepath.Join(dir, defaultSignerJournal)
	}
	return operatorPath(dir, cfg.SignerJournal)
}

func signerFinalizedSource(paths []string, img *genesis.Image) (l1source.ArchivedFacts, error) {
	anchor := img.Anchor()
	source := l1source.ArchivedFacts{anchor.Finality: anchor}
	for _, path := range paths {
		hist, err := jsonfile.Read[l1source.History](path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		anchor, err = hist.Successor(img.SourceAuthority(), anchor)
		if err != nil {
			return nil, err
		}
		source[anchor.Finality] = anchor
	}
	return source, nil
}

func (s *service) openSigner(ctx context.Context, dir string, role Role, history []string, img *genesis.Image) (*rolesigner.Signer, error) {
	cfg, err := jsonfile.Read[OperatorConfig](filepath.Join(dir, OperatorConfigFile))
	if err != nil {
		return nil, err
	}
	source, err := s.configureL1Signer(cfg, role, history, img)
	if err != nil {
		return nil, err
	}
	if cfg.Algorithm != protocol.MLDSA65Algorithm || len(cfg.PublicKey) == 0 {
		return nil, errors.New("operator requires the native ML-DSA-65 algorithm and public key")
	}
	s.roleKey, err = signing.OpenNativeKey(ctx, operatorPath(dir, cfg.KeyFile), operatorPath(dir, cfg.PasswordFile), cfg.KMSKeyARN)
	if err != nil {
		return nil, err
	}
	journal := cfg.journalPath(dir)
	// Provision a new explicit directory separately so a path typo on restart
	// cannot silently replace a journal with an empty one.
	if cfg.SignerJournal != "" {
		if _, err := os.Stat(journal); err != nil { // #nosec G703 -- operator-selected signing journal.
			return nil, fmt.Errorf("open configured signer journal: %w", err)
		}
	}
	operator, err := rolesigner.Open(journal, s.roleKey, protocol.SigningKey{Algorithm: cfg.Algorithm, PublicKey: cfg.PublicKey}, source, img.Schedule)
	if err != nil {
		return nil, err
	}
	if err := operator.BindNetwork(img.NetworkInstanceID()); err != nil {
		return nil, errors.Join(fmt.Errorf("bind signer journal %q to configured network and key: %w", journal, err), operator.Close())
	}
	s.signerJournal = journal
	operator.SigningGuard = s.l1Archive.CheckActive
	return operator, nil
}

func (cfg OperatorConfig) l1Policy(role Role) (l1source.PublicationPolicy, time.Duration, error) {
	policy := l1source.DefaultPublicationPolicy()
	for _, setting := range []struct {
		name   string
		value  anchorDuration
		target *time.Duration
	}{
		{"L1AnchorMaturity", cfg.L1AnchorMaturity, &policy.Maturity},
		{"L1AnchorMinPublishInterval", cfg.L1AnchorMinPublishInterval, &policy.MinPublishInterval},
	} {
		if setting.value == "" {
			continue
		}
		if role != ValidatorRole {
			return policy, 0, fmt.Errorf("%s is only supported on the Validator", setting.name)
		}
		duration, err := time.ParseDuration(string(setting.value))
		if err != nil || duration <= 0 {
			return policy, 0, fmt.Errorf("%s must be a positive duration", setting.name)
		}
		*setting.target = duration
	}
	retention := l1source.DefaultRetention
	if cfg.L1HistoryRetention != "" {
		var err error
		retention, err = time.ParseDuration(cfg.L1HistoryRetention)
		if err != nil {
			return policy, 0, fmt.Errorf("invalid L1HistoryRetention: %w", err)
		}
	}
	if retention != 0 && retention <= policy.Maturity {
		return policy, 0, fmt.Errorf("L1HistoryRetention must be 0 or a duration greater than %s", policy.Maturity)
	}
	return policy, retention, nil
}

// Allow 4 KiB per slot for a JSON execution and Beacon header pair.
// Reserve half the witness for finality evidence and irregular advances.
// Preparation still checks the exact encoded size of every candidate.
func maxAnchorPublishInterval(slotSeconds uint64) time.Duration {
	const headerPairBudget = 4 << 10
	const slots = storage.ReplaySourceLimit / 2 / headerPairBudget
	return slots * time.Duration(slotSeconds) * time.Second // #nosec G115 -- validated L1 authority slot duration.
}

func (s *service) configureL1Signer(cfg OperatorConfig, role Role, history []string, img *genesis.Image) (rolesigner.FinalizedSource, error) {
	policy, retention, err := cfg.l1Policy(role)
	if err != nil {
		return nil, err
	}
	if role == ValidatorRole {
		slotSeconds := img.SourceAuthority().SlotSeconds
		if limit := maxAnchorPublishInterval(slotSeconds); policy.MinPublishInterval > limit {
			return nil, fmt.Errorf("L1AnchorMinPublishInterval exceeds %s for %ds L1 slots and a %d-byte witness limit", limit, slotSeconds, storage.ReplaySourceLimit)
		}
	}
	s.l1Retention = retention
	s.l1Archive = s.node.OpenL1Archive(policy)
	if s.l1Independent.ExecutionURL == "" {
		return signerFinalizedSource(history, img)
	}
	return s.l1Independent, nil
}
