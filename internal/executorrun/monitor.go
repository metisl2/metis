package executorrun

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/txmanager"
	"github.com/metisl2/metis/protocol"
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
	return writeStatus(path, m)
}

type executionMonitor struct {
	Sender    common.Address             `json:"sender"`
	Head      *protocol.Head             `json:"head,omitempty"`
	NextNonce *uint64                    `json:"nextNonce,omitempty"`
	Exposure  *txmanager.PendingExposure `json:"pendingExposure,omitempty"`
	UpdatedAt time.Time                  `json:"updatedAt"`
	LastError string                     `json:"lastError,omitempty"`
}

func writeStatus[T any](path string, status T) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".executor-status-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = json.NewEncoder(f).Encode(status)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
