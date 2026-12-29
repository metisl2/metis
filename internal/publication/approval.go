package publication

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

// programPolicy grants two independent substitutions. Neither signature
// authentication nor the presence of a History opening grants the other.
type programPolicy uint8

const (
	unknownProgram programPolicy = iota
	requireNative
	recoverFromDA
	proveInvalidPayload programPolicy = 1 << 2
)

func (p programPolicy) history() programPolicy { return p &^ proveInvalidPayload }

type approveProgram func(common.Hash, protocol.ProtocolVersion, protocol.DACodecVersion) programPolicy

// Policies are pinned independently of both the operator route file and
// stored evidence. Only releases verifying every parent Published opening,
// UPDATE input and State, History and Signature relation qualify for DA
// recovery. Older reviewed programs must explicitly require native History.
// No production release is installed yet.
var recoveryReleases = map[settlementview.Identity]struct {
	Route    prover.SettlementRoute
	Policies map[common.Hash]programPolicy
}{}

func recoveryApproval(r Route) (approveProgram, error) {
	if release, ok := recoveryReleases[r.Identity]; ok {
		return func(hash common.Hash, v protocol.ProtocolVersion, codec protocol.DACodecVersion) programPolicy {
			if !release.Route.ApprovesHistoricalProgram(r.AcceptedRoute, r.RegistryRoute, r.Rules, hash, v, codec) {
				return unknownProgram
			}
			return release.Policies[hash]
		}, nil
	}
	return developmentApproval(r)
}
