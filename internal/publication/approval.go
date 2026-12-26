package publication

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

type historyPolicy uint8

const (
	unknownProgram historyPolicy = iota
	requireNative
	recoverFromDA
)

type approveProgram func(common.Hash, protocol.ProtocolVersion, protocol.DACodecVersion) historyPolicy

// Policies are pinned independently of both the operator route file and
// stored evidence. Only releases verifying every parent Published opening,
// UPDATE input and State, History and Signature relation qualify for DA
// recovery. Older reviewed programs must explicitly require native History.
// No production release is installed yet.
var recoveryReleases = map[settlementview.Identity]struct {
	Route    prover.SettlementRoute
	Policies map[common.Hash]historyPolicy
}{}

func recoveryApproval(r Route) (approveProgram, error) {
	if release, ok := recoveryReleases[r.Identity]; ok {
		return func(hash common.Hash, v protocol.ProtocolVersion, codec protocol.DACodecVersion) historyPolicy {
			if !release.Route.ApprovesHistoricalProgram(r.AcceptedRoute, r.RegistryRoute, r.Rules, hash, v, codec) {
				return unknownProgram
			}
			return release.Policies[hash]
		}, nil
	}
	return developmentApproval(r)
}
