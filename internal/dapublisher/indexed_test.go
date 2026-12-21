package dapublisher

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/txmanager"
)

type indexedFixture struct {
	prepared.Remote
	live *prepared.Live
}

func (f indexedFixture) Selected(ctx context.Context, c prepared.Cursor) (prepared.Page, error) {
	return f.live.Selected(ctx, c)
}

type openingHook struct {
	signing.WorkingKey
	hook         func()
	opens, calls int
	lose         bool
}

func (h *openingHook) OpenSigner(context.Context) (txmanager.Backend, error) {
	h.opens++
	h.hook()
	return h, nil
}

func (h *openingHook) SignTransaction(ctx context.Context, r txmanager.SigningRequest) (*types.Transaction, error) {
	h.calls++
	tx, e := h.WorkingKey.SignTransaction(ctx, r)
	if h.lose {
		return nil, errors.New("lost signing response")
	}
	return tx, e
}

type indexedHistory struct {
	*prepared.Live
	batches map[common.Hash]da.Prepared
	reads   map[uint64]int
	blob    []byte
}

func (h *indexedHistory) Manifest(ctx context.Context, id common.Hash) (da.Prepared, error) {
	p := h.batches[id]
	height := p.Manifest.EndHeight
	h.reads[height]++
	if height == 65 && h.reads[height] == 1 {
		return da.Prepared{}, context.DeadlineExceeded
	}
	return p, nil
}

func (h *indexedHistory) BlobBytes(context.Context, common.Hash, int) ([]byte, error) {
	return h.blob, nil
}

// The same frozen bytes back the in-process reader and the online HTTP API.
type batchStore struct {
	p     da.Prepared
	blobs []kzg4844.Blob
	fault atomic.Int32
}

func (s *batchStore) Get(id common.Hash) (da.Prepared, error) {
	if id != s.p.ID || s.fault.Load() == 1 {
		return da.Prepared{}, prepared.ErrNotAvailable
	}
	return s.p, nil
}

func (s *batchStore) Blob(_ common.Hash, i uint32) (kzg4844.Blob, error) {
	if s.fault.Load() == 2 && i == 6 {
		return s.blobs[8], nil
	}
	return s.blobs[i], nil
}

func onlineBuilder(t *testing.T, live *prepared.Live) prepared.Remote {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := prepared.ServeOnline(ctx, nil, "127.0.0.1:0", "", writer, live)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		_ = reader.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	line, e := bufio.NewReader(reader).ReadString('\n')
	if e != nil {
		t.Fatal(e)
	}
	return prepared.Remote("http://" + strings.TrimSpace(line))
}
