//go:build metis_dev_recovery

package publication

import (
	"errors"
	"os"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
)

type developmentProfile struct {
	Route                     settlementview.Identity
	ProtocolVersion           protocol.ProtocolVersion
	HistoryVersion            protocol.HistoryVersion
	ProofConfigHash           common.Hash
	NativeProofConfigHash     *common.Hash `json:",omitempty"`
	ProveInvalidPayload       bool
	NativeProveInvalidPayload bool
	RequireNative             bool `json:",omitempty"`
}

// The local test harness pins this deployment before accepting any test
// claims. Neither the archive nor the controller's fixture proof can opt in.
func developmentApproval(r Route) (approveProgram, error) {
	path := os.Getenv("METIS_RECOVERY_APPROVAL")
	if path == "" {
		return nil, nil
	}
	p, err := jsonfile.Read[developmentProfile](path)
	if err != nil {
		return nil, err
	}
	if p.Route != r.Identity {
		return nil, nil
	}
	if _, ok := r.Rules.Versions[p.HistoryVersion]; !ok || p.ProtocolVersion == 0 || p.ProofConfigHash != prover.DevelopmentProfile(p.ProtocolVersion, p.HistoryVersion) {
		return nil, errors.New("invalid isolated settlement recovery approval")
	}
	if p.NativeProofConfigHash != nil {
		expected, err := prover.DevelopmentNativeProfile(p.ProtocolVersion, p.HistoryVersion)
		if err != nil || *p.NativeProofConfigHash != expected {
			return nil, errors.New("invalid historical development approval")
		}
	}
	return func(hash common.Hash, v protocol.ProtocolVersion, codec protocol.DACodecVersion) programPolicy {
		if v != p.ProtocolVersion || codec != da.DevelopmentCodecVersion {
			return unknownProgram
		}
		if p.NativeProofConfigHash != nil && hash == *p.NativeProofConfigHash {
			if p.NativeProveInvalidPayload {
				return requireNative | proveInvalidPayload
			}
			return requireNative
		}
		if hash != p.ProofConfigHash {
			return unknownProgram
		}
		policy := recoverFromDA
		if p.RequireNative {
			policy = requireNative
		}
		if p.ProveInvalidPayload {
			policy |= proveInvalidPayload
		}
		return policy
	}, nil
}
