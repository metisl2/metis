package noderun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/protocol"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/l1source"
	rolesigner "github.com/metisl2/metis/signer"
)

const OperatorConfigFile = "operator.json"

type OperatorConfig struct {
	L1AnchorMaturity   string `json:",omitempty"`
	L1HistoryRetention string `json:",omitempty"`
	L1References       string `json:",omitempty"`
	Algorithm          uint16
	PublicKey          hexutil.Bytes
	Coinbase           common.Address
	KeyFile            string `json:",omitempty"`
	PasswordFile       string `json:",omitempty"`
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
	resolve := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(dir, path)
	}
	source, err := s.configureL1Signer(cfg, role, resolve, history, img)
	if err != nil {
		return nil, err
	}
	if cfg.Algorithm == 0 || len(cfg.PublicKey) == 0 || cfg.KeyFile == "" || cfg.PasswordFile == "" {
		return nil, errors.New("operator requires a native key algorithm, public key, encrypted key file and password file")
	}
	password, err := signing.ReadPasswordFile(resolve(cfg.PasswordFile))
	if err != nil {
		return nil, err
	}
	s.localKey, err = rolesigner.LoadKey(resolve(cfg.KeyFile), password, cfg.Coinbase)
	if err != nil {
		return nil, err
	}
	operator, err := rolesigner.Open(filepath.Join(dir, "signer"), s.localKey, protocol.KeyRecord{Algorithm: cfg.Algorithm, PublicKey: cfg.PublicKey}, source)
	if err != nil {
		return nil, err
	}
	operator.SigningGuard = s.l1Archive.CheckActive
	return operator, nil
}

func (cfg OperatorConfig) l1Policy(role Role) (maturity, retention time.Duration, err error) {
	maturity = l1source.DefaultAnchorMaturity
	if cfg.L1AnchorMaturity != "" {
		if role != ValidatorRole {
			return 0, 0, errors.New("L1AnchorMaturity is only supported on the Validator")
		}
		maturity, err = time.ParseDuration(cfg.L1AnchorMaturity)
		if err != nil || maturity <= 0 {
			return 0, 0, errors.New("L1AnchorMaturity must be a positive duration")
		}
	}
	retention = l1source.DefaultRetention
	if cfg.L1HistoryRetention != "" {
		retention, err = time.ParseDuration(cfg.L1HistoryRetention)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid L1HistoryRetention: %w", err)
		}
	}
	if retention != 0 && retention <= maturity {
		return 0, 0, fmt.Errorf("L1HistoryRetention must be 0 or a duration greater than %s", maturity)
	}
	return maturity, retention, nil
}

func (s *service) configureL1Signer(cfg OperatorConfig, role Role, resolve func(string) string, history []string, img *genesis.Image) (rolesigner.FinalizedSource, error) {
	maturity, retention, err := cfg.l1Policy(role)
	if err != nil {
		return nil, err
	}
	s.l1Retention = retention
	s.l1Archive = s.node.OpenL1Archive(maturity)
	s.l1Wake = make(chan struct{}, 1)
	if cfg.L1References == "" {
		return signerFinalizedSource(history, img)
	}
	validator, sequencer, err := l1source.ReadReferences(resolve(cfg.L1References))
	if err != nil {
		return nil, err
	}
	primary, independent := validator, sequencer
	if s.index == 0 {
		primary, independent = sequencer, validator
	}
	s.collector = &l1source.Collector{
		Archive: s.l1Archive, Primary: primary, Independent: independent,
		Coverage: s.node.PublishedL1Coverage,
	}
	return independent, nil
}
