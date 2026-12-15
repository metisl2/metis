package executorrun

import (
	"time"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/internal/telemetry"
)

type proofMonitor struct {
	indexer.Status
	UpdatedAt          time.Time  `json:"updatedAt"`
	LastSuccessfulSync *time.Time `json:"lastSuccessfulSync,omitempty"`
	LastError          string     `json:"lastError,omitempty"`
}

func (m *proofMonitor) synced() {
	now := time.Now().UTC()
	m.LastSuccessfulSync = &now
}

func (m *proofMonitor) write(c proofConfig, index *indexer.Index, cycleErr error) error {
	status, err := index.Status()
	if err != nil {
		return err
	}
	m.Status = status
	m.UpdatedAt = time.Now().UTC()
	m.LastError = ""
	if cycleErr != nil {
		m.LastError = cycleErr.Error()
	}
	path := c.StatusFile
	if path == "" {
		path = c.Database + ".status.json"
	}
	return telemetry.WriteStatus(path, m)
}
