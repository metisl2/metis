package prover

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

// SettlementProgram identifies the approved artifact set for one proof route.
type SettlementProgram struct {
	AggregationProgramID, ChildProgramsCommitment, VerificationKeyCommitment, BackendJournalSchema common.Hash
}

// ProofConfig identifies the reusable program for one history version.
// Network approval and the Registry route are checked separately.
type ProofConfig struct {
	HistoryVersion    protocol.HistoryVersion
	SettlementProgram SettlementProgram
}

// ApprovedProgram is the local deployment approval for a ProofConfigHash.
// The route set is obtained from the approved program artifacts independently
// of all worker inputs. Disabling it only stops new admissions.
type ApprovedProgram struct {
	ProofConfig
	Aggregation ProgramRoute
	Children    map[TaskKind]ProgramRoute
	Enabled     bool
}

// SettlementRoute pins deployment identity independently of program approval.
// Multiple programs may coexist at the same protocol and history versions.
type SettlementRoute struct {
	Network, Settlement, HistoryInstance common.Hash
	Registry                             common.Address
	Rules                                checkpoint.Rules
	Programs                             map[common.Hash]ApprovedProgram // ProofConfigHash is the only index.
}

func uintWord(n uint64) (w common.Hash) {
	binary.BigEndian.PutUint64(w[24:], n)
	return w
}

func configDomain(label string) common.Hash {
	return crypto.Keccak256Hash([]byte(label))
}

// These preimages start with a hashed domain followed by complete ABI words.
func hashWords(label string, words ...common.Hash) common.Hash {
	raw := make([]byte, 0, (1+len(words))*common.HashLength)
	raw = append(raw, configDomain(label).Bytes()...)
	for _, word := range words {
		raw = append(raw, word[:]...)
	}
	return crypto.Keccak256Hash(raw)
}

func (p SettlementProgram) Commitment() (common.Hash, error) {
	if missing(p.AggregationProgramID, p.ChildProgramsCommitment, p.VerificationKeyCommitment, p.BackendJournalSchema) {
		return common.Hash{}, errors.New("incomplete settlement program")
	}
	return hashWords("METIS_SETTLEMENT_PROGRAM_V1", p.AggregationProgramID, p.ChildProgramsCommitment, p.VerificationKeyCommitment, p.BackendJournalSchema), nil
}

// ScheduleCommitment covers the initial version and every activation through
// version inclusive. The initial version has an empty array. The ABI offset
// is three words from the start of (domain, initialVersion, upgrades).
func ScheduleCommitment(schedule protocol.Schedule, version protocol.ProtocolVersion) (common.Hash, error) {
	initial := schedule.InitialVersion()
	upgrades := schedule.Upgrades()
	count := 0
	for count < len(upgrades) && upgrades[count].Version <= version {
		count++
	}
	if initial == 0 || version != initial && (count == 0 || upgrades[count-1].Version != version) {
		return common.Hash{}, errors.New("proof version absent from protocol schedule")
	}
	words := []common.Hash{uintWord(uint64(initial)), uintWord(3 * common.HashLength), uintWord(uint64(count))}
	for _, u := range upgrades[:count] {
		words = append(words, uintWord(u.Timestamp), uintWord(uint64(u.Version)))
	}
	return hashWords("METIS_SOURCE_PROFILE_SCHEDULE_V1", words...), nil
}

// Hash commits eight static ABI words (256 bytes). ProtocolVersion, codec and
// HistoryVersion occupy [32,64), [64,96) and [160,192) as big-endian uint32
// with 28 leading zero bytes. Deployment identities, Beacon parameters and
// activation times are checked independently of this reusable program hash.
func (c ProofConfig) Hash(version protocol.ProtocolVersion, codec protocol.DACodecVersion) (common.Hash, error) {
	if version == 0 || c.HistoryVersion == 0 || codec != da.DevelopmentCodecVersion {
		return common.Hash{}, errors.New("unsupported protocol, history or DA rules")
	}
	program, err := c.SettlementProgram.Commitment()
	if err != nil {
		return common.Hash{}, err
	}
	return profileHash(version, codec, c.HistoryVersion, program), nil
}

func profileHash(version protocol.ProtocolVersion, codec protocol.DACodecVersion, history protocol.HistoryVersion, program common.Hash) common.Hash {
	return hashWords("METIS_SETTLEMENT_PROFILE_CONFIG_V1", uintWord(uint64(version)), uintWord(uint64(codec)),
		configDomain("METIS_DA_BLOB_KZG_V1"), configDomain("METIS_BLOB_ROOT_V1"),
		uintWord(uint64(history)), program, configDomain("METIS_SETTLEMENT_PUBLIC_VALUES_V2"))
}

// ApprovesHistoricalProgram checks a historical acceptance against independently
// approved historical releases. Enabled controls admission of new work only.
// Child and key commitments are backend-specific artifacts of that release.
func (r SettlementRoute) ApprovesHistoricalProgram(settlement checkpoint.AcceptedRoute, registry checkpoint.RegistryRoute, rules checkpoint.Rules, config common.Hash, version protocol.ProtocolVersion, codec protocol.DACodecVersion) bool {
	p, ok := r.Programs[config]
	if !ok || missing(r.Network, r.Settlement, r.HistoryInstance, r.Rules.Genesis) || r.Registry == (common.Address{}) || r.Network != settlement.Network || r.Settlement != settlement.Instance || r.Registry != registry.Registry || r.HistoryInstance != registry.HistoryInstance || r.Rules.Genesis != rules.Genesis {
		return false
	}
	preset, ok := rules.Versions[p.HistoryVersion]
	approved, exists := r.Rules.Versions[p.HistoryVersion]
	if !ok || !exists || !preset.Valid() || approved != preset {
		return false
	}
	hash, err := p.Hash(version, codec)
	if err != nil || hash != config || p.Aggregation.ProgramID != p.SettlementProgram.AggregationProgramID || missing(p.Aggregation.VerifyingKeyID, p.Aggregation.FormatID) {
		return false
	}
	for _, kind := range []TaskKind{State, DataAvailability, PublicSignatureRange, History} {
		child := p.Children[kind]
		if missing(child.ProgramID, child.VerifyingKeyID, child.FormatID) {
			return false
		}
	}
	return true
}
