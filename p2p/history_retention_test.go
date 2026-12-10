package p2p

import (
	"bytes"
	"errors"
	"testing"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestHistoryExportDuringPrune(t *testing.T) {
	reading, finishRead := make(chan struct{}), make(chan struct{})
	released := false
	bundle := storage.ReplayBundle{Record: []byte("retained record"), Witness: []byte("installed witness")}
	s := &HistoryServer{host: &Host{}, export: func(uint64, uint64) (storage.ReplayBundle, storage.WitnessIndex, error) {
		if released {
			return storage.ReplayBundle{}, storage.WitnessIndex{}, storage.ErrSignedRecordUnavailable
		}
		close(reading)
		<-finishRead
		return bundle, storage.WitnessIndex{}, nil
	}}
	type result struct {
		object *HistoryObject
		err    error
	}
	read := make(chan result, 1)
	go func() { o, err := s.Object(1); read <- result{o, err} }()
	<-reading
	pruning, done := make(chan struct{}), make(chan error, 1)
	go func() {
		close(pruning)
		done <- s.Prune(1, 1, func() error { released = true; return nil })
	}()
	<-pruning
	close(finishRead)
	first := <-read
	if first.err != nil {
		t.Fatal(first.err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	chunk, err := first.object.Chunk(ChunkRequest{Height: 1, Content: first.object.Manifest.Content})
	expected, marshalErr := protocol.MarshalSSZ(&bundle)
	if err != nil || marshalErr != nil || !bytes.Equal(chunk, expected) {
		t.Fatal("in-flight object lost contents", err, marshalErr)
	}
	if _, err := s.Object(1); !errors.Is(err, storage.ErrSignedRecordUnavailable) {
		t.Fatal("stale cache served a new export after release", err)
	}
}
