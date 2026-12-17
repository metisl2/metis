package indexer

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

// OpenReadOnly serves offline queries without creating an empty index by mistake.
func OpenReadOnly(dir string) (*Index, error) {
	db, err := pebble.Open(dir, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true})
	if err != nil {
		return nil, err
	}
	return &Index{db: db, readOnly: true}, nil
}

type Status struct {
	Metis        *Snapshot         `json:"metis"`
	Ethereum     *EthereumSnapshot `json:"ethereum"`
	DiskBytes    uint64            `json:"diskBytes"`
	LiveWALBytes uint64            `json:"liveWALBytes"`
}

// Status takes both durable cursors from the same Pebble sequence number.
func (x *Index) Status() (Status, error) {
	s := x.db.NewSnapshot()
	defer func() { _ = s.Close() }()
	read := func(key []byte) ([]byte, error) {
		b, closer, err := s.Get(key)
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		defer func() { _ = closer.Close() }()
		return bytes.Clone(b), nil
	}
	var result Status
	m, err := read(cursorKey)
	if err != nil {
		return result, err
	}
	if m != nil {
		if err = json.Unmarshal(m, &result.Metis); err != nil {
			return result, err
		}
	}
	e, err := read(ethCursor)
	if err != nil {
		return result, err
	}
	if e != nil {
		if err = json.Unmarshal(e, &result.Ethereum); err != nil {
			return result, err
		}
	}
	metrics := x.db.Metrics()
	result.DiskBytes, result.LiveWALBytes = metrics.DiskSpaceUsage(), metrics.WAL.Size
	return result, nil
}
