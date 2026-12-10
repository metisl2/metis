package da

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

const DefaultSignatureHistory = 1024

type RecoveryArchive struct{ FailureDomain, Root string }

func CheckRecoveryDomains(pair []RecoveryArchive) error {
	if len(pair) != 2 || pair[0].FailureDomain == "" || pair[1].FailureDomain == "" || pair[0].FailureDomain == pair[1].FailureDomain {
		return errors.New("two distinct archive failure domains required")
	}
	if pair[0].Root == "" || pair[1].Root == "" || filepath.Clean(pair[0].Root) == filepath.Clean(pair[1].Root) {
		return errors.New("two separate archive roots required")
	}
	return nil
}

// RecoveryCoverage is issued only after the recovery verifier has independently
// restored the specific finalized Batch from each configured failure domain.
type RecoveryCoverage struct {
	manifest BatchManifest
	accepted common.Hash
	domains  [2]string
}

func (c RecoveryCoverage) Batch() (BatchManifest, common.Hash, [2]string) {
	return c.manifest, c.accepted, c.domains
}

func VerifyRecoveryPair(pair []RecoveryArchive, target protocol.FinalizedRange, recover func(RecoveryArchive) (BatchManifest, error)) (RecoveryCoverage, error) {
	var c RecoveryCoverage
	if err := CheckRecoveryDomains(pair); err != nil {
		return c, err
	}
	if target.ID == (common.Hash{}) || target.BatchID == (common.Hash{}) || target.Outbox == nil {
		return c, errors.New("missing finalized archive target")
	}
	var first os.FileInfo
	for i, a := range pair {
		info, err := os.Stat(a.Root)
		if err != nil {
			return RecoveryCoverage{}, err
		}
		if !info.IsDir() || first != nil && os.SameFile(first, info) {
			return RecoveryCoverage{}, errors.New("duplicate or invalid recovery mount")
		}
		first = info
		m, err := recover(a)
		if err != nil {
			return RecoveryCoverage{}, fmt.Errorf("archive %s: %w", a.FailureDomain, err)
		}
		id, err := m.ID()
		if err != nil || id != target.BatchID || m.EndHeight != target.Head.H || m.LastBlockID != target.Head.BlockID {
			return RecoveryCoverage{}, errors.Join(err, errors.New("archive recovered a different finalized batch"))
		}
		c.domains[i] = a.FailureDomain
		c.manifest = m
	}
	c.accepted = target.ID
	return c, nil
}
