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
