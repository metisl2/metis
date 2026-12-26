package noderun

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/telemetry"
)

const (
	HistoryFull    = "full"
	HistoryArchive = "archive"

	defaultWitnessHistory = 1024
	defaultCLStateHistory = 2048
	defaultELStateHistory = 1024
	defaultLogHistory     = 65536
	historyRetryInterval  = 30 * time.Second
)

type HistoryConfig struct {
	SignatureHistory  *uint64              `json:",omitempty"`
	HistoryWitness    *uint64              `json:",omitempty"`
	SignatureArchives []da.RecoveryArchive `json:",omitempty"`
	Mode              string               `json:",omitempty"`
	Witness           *uint64              `json:",omitempty"`
	CLState           *uint64              `json:",omitempty"`
	State             *uint64              `json:",omitempty"`
	Logs              *uint64              `json:",omitempty"`
	DisableLogs       bool                 `json:",omitempty"`
	Transactions      uint64               `json:",omitempty"`
	FinalityEvidence  string               `json:",omitempty"`
	SettlementRoute   string               `json:",omitempty"`
}

type historySettings struct {
	SignatureHistory, HistoryWitness            uint64
	SignatureArchives                           []da.RecoveryArchive
	Mode                                        string
	Witness, CLState, State, Logs, Transactions uint64
	DisableLogs                                 bool
	FinalityEvidence, SettlementRoute           string
}

func (c MemberConfig) retention() (historySettings, error) {
	if c.History.Mode == HistoryFull && (c.Role == ValidatorRole || c.Role == SequencerRole) {
		for _, window := range []*uint64{c.History.CLState, c.History.State} {
			if window != nil && *window != 0 {
				return historySettings{}, errors.New("signing nodes require complete CL/EL state retention")
			}
		}
		// State rotation would introduce a snapshot base that signing cannot use.
		var allState uint64
		c.History.CLState, c.History.State = &allState, &allState
	}
	return c.Config.retention()
}

func (c Config) retention() (historySettings, error) {
	mode := c.History.Mode
	if mode == "" {
		mode = HistoryArchive
	}
	if mode != HistoryFull && mode != HistoryArchive {
		return historySettings{}, errors.New("history.mode must be full or archive")
	}
	h := historySettings{SignatureHistory: da.DefaultSignatureHistory, SignatureArchives: c.History.SignatureArchives, Mode: mode, DisableLogs: c.History.DisableLogs, Transactions: c.History.Transactions,
		FinalityEvidence: c.History.FinalityEvidence, SettlementRoute: c.History.SettlementRoute}
	if mode == HistoryFull {
		h.Witness, h.CLState, h.State, h.Logs = defaultWitnessHistory, defaultCLStateHistory, defaultELStateHistory, defaultLogHistory
	}
	for _, value := range []struct {
		configured *uint64
		effective  *uint64
	}{{c.History.SignatureHistory, &h.SignatureHistory}, {c.History.HistoryWitness, &h.HistoryWitness}, {c.History.Witness, &h.Witness}, {c.History.CLState, &h.CLState},
		{c.History.State, &h.State}, {c.History.Logs, &h.Logs}} {
		if value.configured != nil {
			*value.effective = *value.configured
		}
	}
	if mode == HistoryArchive && (h.HistoryWitness != 0 || h.Witness != 0 || h.CLState != 0 || h.State != 0) {
		return h, errors.New("archive history mode requires full Witness and state retention, including L1 History")
	}
	if (h.CLState == 0) != (h.State == 0) {
		return h, errors.New("state pruning requires two positive CL/EL windows")
	}
	if h.SettlementRoute != "" && c.L1References == "" {
		return h, errors.New("settlement synchronization requires two L1 references")
	}
	if len(h.SignatureArchives) > 0 {
		if err := da.CheckRecoveryDomains(h.SignatureArchives); err != nil {
			return h, err
		}
		if h.SettlementRoute == "" {
			return h, errors.New("signature archives require an approved settlement route")
		}
	}
	if h.FinalityEvidence != "" && h.SettlementRoute == "" {
		return h, errors.New("finality evidence requires a settlement route")
	}
	return h, nil
}

func (s *service) signalHistory() {
	wake(s.signatureWake)
	wake(s.historyWake)
}

func (s *service) maintainHistory(ctx context.Context) {
	ticker := time.NewTicker(historyRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.historyWake:
		}
		s.mu.Lock()
		taskCtx, end := telemetry.Start(ctx, "maintenance", "tx_index")
		changed, more, err := s.node.MaintainTransactionIndex(s.retention.Transactions)
		finishMaintenance(taskCtx, "tx_index", changed, err, end)
		s.mu.Unlock()
		s.statusMu.Lock()
		s.historyStatus.IndexError = errorText(err)
		s.statusMu.Unlock()
		if more && err == nil {
			s.signalHistory()
		}
		if s.retention.Mode == HistoryArchive {
			taskCtx, end := telemetry.Start(ctx, "maintenance", "recovery_snapshot")
			err := s.maintainRecoverySnapshots(taskCtx)
			finishMaintenance(taskCtx, "recovery_snapshot", false, err, end)
		}
		s.runHistoryMaintenance(ctx)
		if s.retention.Witness > 0 {
			s.autoPruneWitnesses(ctx)
		}
		if s.retention.CLState > 0 {
			taskCtx, end := telemetry.Start(ctx, "maintenance", "state_prune")
			before := s.node.History().StateAnchor()
			err := s.maintainState(taskCtx)
			finishMaintenance(taskCtx, "state_prune", s.node.History().StateAnchor() != before, err, end)
			s.statusMu.Lock()
			s.historyStatus.StateWaiting = errorText(err)
			s.statusMu.Unlock()
		}
		s.mu.Lock()
		s.refreshHistoryRanges()
		s.mu.Unlock()
	}
}

// History and execution witnesses have separate ranges and failure modes.
// Even after automatic reclamation is disabled, audit earlier retirements.
func (s *service) runHistoryMaintenance(ctx context.Context) {
	if s.retention.HistoryWitness == 0 {
		if p, err := s.node.History().HistoryProgress(); err == nil && p.Through == 0 {
			return
		}
	}
	taskCtx, end := telemetry.Start(ctx, "maintenance", "history_witness")
	changed, err := s.maintainHistoryWitness(taskCtx, false)
	finishMaintenance(taskCtx, "history_witness", changed, err, end)
	s.statusMu.Lock()
	s.historyStatus.HistoryWaiting = errorText(err)
	s.statusMu.Unlock()
	if changed && err == nil {
		s.signalHistory()
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type historyProgress struct {
	IndexError, WitnessWaiting, StateWaiting, SignatureWaiting, HistoryWaiting string
}

var errMaintenanceWaiting = errors.New("history maintenance waiting")

func finishMaintenance(ctx context.Context, task string, changed bool, err error, end func(string)) {
	result := "no_work"
	switch {
	case errors.Is(err, errMaintenanceWaiting), errors.Is(err, errPruneBusy), errors.Is(err, errPruneArchives), errors.Is(err, errArchiveUnavailable):
		result = "waiting"
	case err != nil:
		result = "error"
		telemetry.Log(ctx, slog.LevelWarn, "history maintenance failed", "task", task, "result", telemetry.Result(err))
	case changed:
		result = "advanced"
	}
	end(result)
}
