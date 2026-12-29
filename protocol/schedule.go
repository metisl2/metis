package protocol

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params/forks"
)

var (
	ErrUnsupportedVersion = errors.New("unsupported protocol version")
	ErrScheduleConflict   = errors.New("protocol schedule conflict")
)

// ProtocolUpgrade takes effect at Timestamp, including prebuilt Opens.
type ProtocolUpgrade struct {
	Timestamp uint64
	Version   ProtocolVersion
}

// Schedule is immutable after validation. An announced future version need
// not be executable by this build.
type Schedule struct {
	rules    map[ProtocolVersion]VersionRules
	initial  ProtocolVersion
	upgrades []ProtocolUpgrade
}

// VersionRules is compiled into the client, independently of network dates.
// A transition must name its exact predecessor, including for direct jumps.
type VersionRules struct {
	Signing, Enrollment                SignaturePolicy
	AuthenticationVersion              Hash
	ExecutionFork                      forks.Fork
	DAEnvelopeUnits                    uint32
	HubCodeHash, DepositEscrowCodeHash common.Hash
}

type RuleTransition struct {
	From, To ProtocolVersion
	Rules    VersionRules
}

var v1Rules = VersionRules{
	Signing:               SignaturePolicyFor(ProtocolV1),
	Enrollment:            EnrollmentPolicyFor(ProtocolV1),
	ExecutionFork:         forks.Amsterdam,
	DAEnvelopeUnits:       128,
	AuthenticationVersion: Hash(common.HexToHash("0x425abacc2f463da983b2586904df67616b80eeea8620a0f3ecdfab11e54dd47c")),
	HubCodeHash:           common.HexToHash("0x3327432fd2a8b8084d415327a188766d0124bd0a396a1a92bf1afde0b10ac56e"),
	DepositEscrowCodeHash: common.HexToHash("0x08cafb19aba12a2f690aec6f45dfa7db56ae0bc481d3aa46c4eff91b719ffb2e"),
}

func V1Rules() VersionRules { return v1Rules }

func NewSchedule(initial ProtocolVersion, genesisTime uint64, upgrades []ProtocolUpgrade, supported ...RuleTransition) (Schedule, error) {
	if initial == 0 {
		return Schedule{}, errors.New("missing initial protocol version")
	}
	rules := map[ProtocolVersion]VersionRules{ProtocolV1: V1Rules()}
	t, v := genesisTime, initial
	for _, u := range upgrades {
		for _, transition := range supported {
			if transition.From == v && transition.To == u.Version {
				if _, ok := rules[v]; !ok || !transition.Rules.Signing.Known() || !transition.Rules.Enrollment.Known() || transition.Rules.AuthenticationVersion == (Hash{}) || transition.Rules.DAEnvelopeUnits == 0 || transition.Rules.ExecutionFork < rules[v].ExecutionFork || transition.Rules.ExecutionFork > forks.Bogota {
					return Schedule{}, errors.New("incomplete protocol transition")
				}
				if transition.Rules.HubCodeHash == (common.Hash{}) || transition.Rules.DepositEscrowCodeHash == (common.Hash{}) {
					return Schedule{}, errors.New("missing approved predeploy code hash")
				}
				rules[u.Version] = transition.Rules
			}
		}
		_, direct := rules[u.Version]
		if u.Timestamp <= t || u.Version <= v || u.Version-v != 1 && !direct {
			return Schedule{}, fmt.Errorf("invalid protocol upgrade from V%d at %d to V%d at %d", v, t, u.Version, u.Timestamp)
		}
		t, v = u.Timestamp, u.Version
	}
	return Schedule{rules, initial, slices.Clone(upgrades)}, nil
}

func (s Schedule) InitialVersion() ProtocolVersion { return s.initial }
func (s Schedule) Upgrades() []ProtocolUpgrade     { return append([]ProtocolUpgrade{}, s.upgrades...) }

func (s Schedule) after(t uint64) int {
	return sort.Search(len(s.upgrades), func(i int) bool { return s.upgrades[i].Timestamp > t })
}

func (s Schedule) VersionAt(t uint64) ProtocolVersion {
	if i := s.after(t); i > 0 {
		return s.upgrades[i-1].Version
	}
	return s.initial
}

func (s Schedule) NextUpgrade(t uint64) (ProtocolUpgrade, bool) {
	if i := s.after(t); i < len(s.upgrades) {
		return s.upgrades[i], true
	}
	return ProtocolUpgrade{}, false
}

func (s Schedule) UpgradesBetween(from, to uint64) ([]ProtocolUpgrade, error) {
	if from > to {
		return nil, errors.New("backwards execution time interval")
	}
	return slices.Clone(s.upgrades[s.after(from):s.after(to)]), nil
}

// CheckExtension is a release check. Startup may happen after activation.
func (s Schedule) CheckExtension(previous Schedule, releasedAt uint64) error {
	n := len(previous.upgrades)
	if previous.initial != s.initial || len(s.upgrades) < n || !slices.Equal(previous.upgrades, s.upgrades[:n]) {
		return errors.New("approved protocol schedule prefix changed")
	}
	// A signed Open can already target the next second. Compare without
	// adding to the release time so that a near-MaxUint64 release fails closed.
	if len(s.upgrades) > n && s.upgrades[n].Timestamp-1 <= releasedAt {
		return errors.New("protocol upgrade overlaps release or prebuild window")
	}
	return nil
}

// RequireVersion separates schedule lookup from local execution capability.
func (s Schedule) RequireVersion(t uint64) (ProtocolVersion, error) {
	v := s.VersionAt(t)
	if _, known := s.rules[v]; !known {
		var activation uint64
		if i := s.after(t); i > 0 {
			activation = s.upgrades[i-1].Timestamp
		}
		return 0, fmt.Errorf("%w %d active at %d", ErrUnsupportedVersion, v, activation)
	}
	return v, nil
}

func (s Schedule) Rules(v ProtocolVersion) VersionRules { return s.rules[v] }

// RulesAt is for an execution time whose version has already been accepted.
func (s Schedule) RulesAt(t uint64) VersionRules { return s.Rules(s.VersionAt(t)) }

// CheckProduction also applies when restoring a durable signing intent.
// Attempt zero denotes a Validator build, which has no live Open.
func (s Schedule) CheckProduction(c BuildContext, attempt uint64) error {
	v := s.VersionAt(c.ExecutionTime)
	if v != c.ProtocolVersion {
		return fmt.Errorf("%w network %x H=%d Attempt=%d T_exec=%d signed V%d scheduled V%d", ErrScheduleConflict, c.NetworkInstanceID, c.Height, attempt, c.ExecutionTime, c.ProtocolVersion, v)
	}
	_, err := s.RequireVersion(c.ExecutionTime)
	return err
}

func (s Schedule) CheckOpen(o *Open) error {
	return s.CheckProduction(o.Context(), o.Attempt)
}
