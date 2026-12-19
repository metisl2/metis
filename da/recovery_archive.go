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
// restored the Batches of the specific finalized settlement from each configured
// failure domain.
type RecoveryCoverage struct {
	manifests SettledManifests
	accepted  common.Hash
	domains   [2]string
}

// Settlement returns the manifests of the recovered settlement, its Accepted ID
// and the failure domains. The manifests are empty in the zero coverage.
func (c RecoveryCoverage) Settlement() (SettledManifests, common.Hash, [2]string) {
	return c.manifests, c.accepted, c.domains
}

func VerifyRecoveryPair(pair []RecoveryArchive, target protocol.FinalizedRange, recover func(RecoveryArchive) (SettledManifests, error)) (RecoveryCoverage, error) {
	var c RecoveryCoverage
	if err := CheckRecoveryDomains(pair); err != nil {
		return c, err
	}
	if target.ID == (common.Hash{}) || target.BatchCommitment == (common.Hash{}) || target.Outbox == nil {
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
		s, err := recover(a)
		if err != nil {
			return RecoveryCoverage{}, fmt.Errorf("archive %s: %w", a.FailureDomain, err)
		}
		if err := s.Check(); err != nil {
			return RecoveryCoverage{}, fmt.Errorf("archive %s: %w", a.FailureDomain, err)
		}
		id, err := s.ID()
		if err != nil || id != target.BatchCommitment || s.Last().EndHeight != target.Head.H || s.Last().LastBlockID != target.Head.BlockID {
			return RecoveryCoverage{}, errors.Join(err, fmt.Errorf("archive %s recovered a different finalized settlement range", a.FailureDomain))
		}
		if c.manifests != nil && !c.manifests.Equal(s) {
			return RecoveryCoverage{}, errors.New("archives recovered different Batches")
		}
		c.domains[i] = a.FailureDomain
		c.manifests = s
	}
	c.accepted = target.ID
	return c, nil
}
