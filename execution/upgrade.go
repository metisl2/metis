package execution

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/protocol"
)

// Release pairs the network schedule with the predeploy changes compiled
// into this client. V1 has none.
type Release struct {
	Schedule   protocol.Schedule
	Predeploys PredeployUpgrades `json:"-"`
}

// Check identifies and validates a step without access to candidate state.
// Apply runs only for steps selected by Check, after the entire interval passes.
type PredeployUpgrades interface {
	Check(previous protocol.VersionRules, transition protocol.RuleTransition) (bool, error)
	Apply(to protocol.ProtocolVersion, state *PredeployState) error
}

// ExecutionUpgrades validates the entire interval before the first state
// change. The actual parent EL header remains the cursor across CL-only results.
func (f Release) ExecutionUpgrades(config *params.ChainConfig, parent *types.Header, target uint64) ([]protocol.ProtocolUpgrade, error) {
	if target <= parent.Time {
		return nil, errors.New("execution time did not advance")
	}
	schedule := f.Schedule
	previous, err := schedule.RequireVersion(parent.Time)
	if err != nil {
		return nil, err
	}
	if config.LatestFork(parent.Time) != schedule.Rules(previous).ExecutionFork {
		return nil, errors.New("parent execution fork differs from schedule")
	}
	due, err := schedule.UpgradesBetween(parent.Time, target)
	if err != nil {
		return nil, err
	}
	// UpgradesBetween returns a private copy. Keep only steps that change EL state.
	steps := due[:0]
	for _, u := range due {
		if _, err = schedule.RequireVersion(u.Timestamp); err != nil {
			return nil, err
		}
		old, next := schedule.Rules(previous), schedule.Rules(u.Version)
		if config.LatestFork(u.Timestamp) != next.ExecutionFork {
			return nil, errors.New("execution upgrade differs from schedule")
		}
		var apply bool
		if f.Predeploys != nil {
			apply, err = f.Predeploys.Check(old, protocol.RuleTransition{From: previous, To: u.Version, Rules: next})
			if err != nil {
				return nil, err
			}
		}
		if apply {
			steps = append(steps, u)
		} else if old.HubCodeHash != next.HubCodeHash || old.DepositEscrowCodeHash != next.DepositEscrowCodeHash {
			return nil, fmt.Errorf("missing predeploy transition V%d to V%d", previous, u.Version)
		}
		previous = u.Version
	}
	if config.LatestFork(target) != schedule.Rules(previous).ExecutionFork {
		return nil, errors.New("candidate execution fork differs from schedule")
	}
	return steps, nil
}

// PredeployState keeps hard-fork writes and SYSTEM calls in the isolated
// candidate at Amsterdam access index zero.
type PredeployState struct {
	candidate *Candidate
	evm       *vm.EVM
}

func (s *PredeployState) ReplaceCode(address common.Address, code []byte) {
	c := s.candidate
	rules := s.evm.GetRules()
	c.postState.SetTxContext(common.Hash{}, 0, 0)
	c.postState.Prepare(rules, params.SystemAddress, c.Header.Coinbase, &address, nil, nil)
	c.postState.SetCode(address, code, tracing.CodeChangeUnspecified)
	c.Accesses.Merge(c.postState.Finalise(rules))
}

func (s *PredeployState) SystemCall(address common.Address, data []byte) ([]byte, error) {
	out, _, err := s.candidate.systemCall(s.evm, address, data, 0)
	return out, err
}

func (c *Candidate) upgradePredeploys(evm *vm.EVM, f NormalContext, steps []protocol.ProtocolUpgrade) error {
	for _, step := range steps {
		if err := f.Predeploys.Apply(step.Version, &PredeployState{c, evm}); err != nil {
			return fmt.Errorf("apply predeploy transition to V%d: %w", step.Version, err)
		}
		if err := f.verifyRequestContracts(c.postState, step.Timestamp); err != nil {
			return err
		}
	}
	return nil
}
