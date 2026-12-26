//go:build metis_dev_recovery

package prover

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/protocol"
)

// DevelopmentProfile is the controlled verifier's zero program commitment.
// It cannot identify or authorize any production program.
func DevelopmentProfile(version protocol.ProtocolVersion, history protocol.HistoryVersion) common.Hash {
	return profileHash(version, da.DevelopmentCodecVersion, history, common.Hash{})
}

// DevelopmentNativeProfile identifies the retired native-only fixture used
// alongside the DA recovery fixture on one development settlement route.
func DevelopmentNativeProfile(version protocol.ProtocolVersion, history protocol.HistoryVersion) (common.Hash, error) {
	c := ProofConfig{HistoryVersion: history, SettlementProgram: SettlementProgram{
		AggregationProgramID:      configDomain("Metis.Dev.NativeHistory.Aggregation"),
		ChildProgramsCommitment:   configDomain("Metis.Dev.NativeHistory.Children"),
		VerificationKeyCommitment: configDomain("Metis.Dev.NativeHistory.Key"),
		BackendJournalSchema:      configDomain("Metis.Dev.NativeHistory.Journal"),
	}}
	return c.Hash(version, da.DevelopmentCodecVersion)
}
