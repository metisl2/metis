package publication

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

// Codec 1 always needs native History. A reviewed aggregate can
// authenticate detached signatures for an observer. Using that history
// for signer reconciliation requires an additional release decision.
type programPolicy uint8

const (
	unknownProgram programPolicy = iota
	observer
	signer
)

func (p programPolicy) allowsUnsigned() bool { return p == observer || p == signer }
func (p programPolicy) allowsSigning() bool  { return p == signer }

type approveProgram func(common.Hash, protocol.ProtocolVersion, protocol.DACodecVersion) programPolicy

// A release pins the deployment independently of evidence and operator files.
type recoveryRelease struct {
	Route    prover.SettlementRoute
	Policies map[common.Hash]programPolicy
}

// No production release is installed.
var recoveryReleases = map[settlementview.Identity]recoveryRelease{}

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
