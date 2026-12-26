package noderun

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func (c MemberConfig) syncMode() string {
	switch {
	case c.Role == ValidatorRole || c.Role == SequencerRole:
		return "gateways"
	case c.Public:
		return "public"
	case len(c.Seeds) > 0:
		return "dedicated"
	default:
		return "publication"
	}
}

// FreshOpen is the outcome of the last live gate, never a reusable permission.
// A recovered Result can be installed without ever passing through this gate.
type openCheck struct {
	ParentH       uint64
	ParentBlockID common.Hash
	Observed      time.Time
	Passed        bool
	Reason        string
}

type productionStatus struct {
	Stage, Reason        string
	Duty                 string `json:",omitempty"`
	ParentH              uint64
	ParentBlockID        common.Hash
	Observed             time.Time
	UsableGateways       int
	GatewaysAtH          uint64
	FreshOpen            *openCheck `json:",omitempty"`
	LastRecoveredResultH uint64     `json:",omitempty"`
}

type localStatus struct {
	PeerID           peer.ID
	Role             Role
	SyncMode         string
	Head             protocol.Head
	L1Source         metisnode.SourceStatus
	Slot             uint64
	LastAdvance      time.Time                   `json:",omitzero"`
	Remote           *telemetry.RemoteHead       `json:",omitempty"`
	Settlement       *metisnode.SettlementSample `json:",omitempty"`
	SettlementCheck  *metisnode.SettlementCheck  `json:",omitempty"`
	StateScheme      string
	Retention        historySettings
	History          historyProgress
	HistoryWitness   *metisnode.HistoryProgress `json:",omitempty"`
	HistoryDiskDelta int64
	Ranges           metisnode.HistoryRanges
	RangesAtH        uint64
	ProgressObserved time.Time         `json:",omitzero"`
	Production       *productionStatus `json:",omitempty"`
	syncProgress
}

// Metrics use a maintenance sample so scrapes never wait for the log index.
func (s *service) refreshHistoryRanges() {
	ranges := s.node.History().Ranges()
	s.statusMu.Lock()
	s.ranges = ranges
	s.statusMu.Unlock()
}

func (s *service) setProgress(progress syncProgress) {
	s.statusMu.Lock()
	s.progress, s.progressAt = progress, time.Now()
	s.statusMu.Unlock()
}

func (s *service) nodeStatus(w http.ResponseWriter, _ *http.Request) {
	view := s.node.History()
	out := localStatus{
		PeerID: s.host.ID(), Role: s.role, SyncMode: s.syncMode,
		Head: view.Head(), Slot: view.Head().H, L1Source: view.SourceStatus(),
		LastAdvance: view.LastAdvance(), Settlement: view.PublishedSettlement(), SettlementCheck: view.LastSettlementCheck(), Retention: s.retention,
		Ranges: view.Ranges(), RangesAtH: view.Head().H, StateScheme: view.StateScheme(),
	}
	if s.metrics != nil {
		out.Remote = s.metrics.Remote()
	}
	s.statusMu.RLock()
	out.History, out.syncProgress, out.ProgressObserved = s.historyStatus, s.progress, s.progressAt
	out.HistoryDiskDelta = s.lastHistoryDiskDelta
	production := s.production
	s.statusMu.RUnlock()
	if p, err := view.HistoryProgress(); err != nil {
		out.History.HistoryWaiting = err.Error()
	} else if p.Through != 0 {
		out.HistoryWitness = &p
		out.Ranges.HistoryPrunedThrough = p.Through
	}
	if out.State == "" {
		out.State, out.Reason = waitingSource, "waiting for initial synchronization"
	}
	if view.Halted() {
		if out.State != safetyHalt {
			out.syncProgress = syncProgress{State: safetyHalt, Reason: consensus.ErrSafetyHalt.Error()}
		}
		production.Stage, production.Reason = safetyHalt, out.Reason
	}
	if s.role == ValidatorRole || s.role == SequencerRole {
		if production.Stage == "" {
			production.Stage = "starting"
		}
		out.Production = &production
	}
	_ = json.NewEncoder(w).Encode(out)
}

// Summarize the last source check. Only the installer can attribute an
// advance, since an urgent Open can replace the background download.
func (p *syncProgress) recordSource(id peer.ID, err error) {
	switch {
	case p.State == blockedHistory:
		return
	case p.State == waitingHeader && errors.Is(err, errSyncing):
		return
	case err == nil:
		*p = syncProgress{State: waitingHeader, Source: id}
	case errors.Is(err, errSyncing):
		*p = syncProgress{State: "checking_source", Source: id, Reason: err.Error()}
	default:
		*p = syncProgress{State: blockedHistory, Source: id, Reason: err.Error()}
	}
}

func dutyName(p protocol.SigningPurpose) string {
	switch p {
	case protocol.OpenSigning:
		return "open"
	case protocol.SelectionSigning:
		return "selection"
	case protocol.ResultSigning:
		return "result"
	case protocol.BidSigning:
		return "bid"
	}
	return ""
}

func (s *service) pendingDuty(parent protocol.Head) string {
	if s.signer == nil {
		return ""
	}
	duty, err := s.signer.PendingDuty(parent.H + 1)
	if err != nil {
		return "unknown"
	}
	return dutyName(duty)
}

// Called under the coordinator after validating the saved auction.
func (s *service) reportRecovery(p protocol.SigningPurpose) {
	duty := dutyName(p)
	s.reportDuty(s.node.Head(), duty, "recovering_"+duty, "")
}

func (s *service) reportDuty(parent protocol.Head, duty, stage, reason string) {
	s.statusMu.Lock()
	s.production.update(parent, stage, reason)
	s.production.Duty = duty
	s.statusMu.Unlock()
}

func (s *service) reportGateways(ctx context.Context, parent protocol.Head, usable int, stage, reason string) {
	duty := s.pendingDuty(parent)
	if stage == "waiting_open" && duty == "bid" {
		stage = "bid_pending"
	}
	s.statusMu.Lock()
	previous := s.production.UsableGateways
	s.production.UsableGateways, s.production.GatewaysAtH = usable, parent.H
	s.production.update(parent, stage, reason)
	s.production.Duty = duty
	s.statusMu.Unlock()
	if s.metrics != nil {
		if usable != previous {
			telemetry.Log(ctx, slog.LevelInfo, "usable gateway count changed", "usable", usable)
		}
		s.metrics.Usable.WithLabelValues().Set(float64(usable))
	}
}

func (s *service) setProduction(parent protocol.Head, stage, reason string) {
	s.statusMu.Lock()
	s.production.update(parent, stage, reason)
	s.statusMu.Unlock()
}

func (p *productionStatus) update(parent protocol.Head, stage, reason string) {
	if p.ParentBlockID != parent.BlockID {
		p.Duty = ""
	}
	p.Stage, p.Reason, p.Observed = stage, reason, time.Now()
	p.ParentH, p.ParentBlockID = parent.H, parent.BlockID
}

// Called under the coordinator only for a fresh Open.
func (s *service) checkFreshOpen(q *syncSchedule) error {
	parent := s.node.Head()
	check := &openCheck{ParentH: parent.H, ParentBlockID: parent.BlockID, Observed: time.Now()}
	err := s.checkOpenProgress(q)
	if err != nil {
		check.Reason = "gateway progress unconfirmed"
	} else if err = s.checkGatewayLease(q); err != nil {
		check.Reason = "no matching gateway lease"
	} else {
		check.Passed = true
	}
	s.statusMu.Lock()
	s.production.FreshOpen, s.production.Duty = check, ""
	if err == nil {
		s.production.update(parent, "producing", "")
	} else {
		s.production.update(parent, "blocked", check.Reason)
	}
	s.statusMu.Unlock()
	return err
}
