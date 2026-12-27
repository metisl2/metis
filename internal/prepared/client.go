package prepared

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"

	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/l1source"
)

var ErrNotAvailable = errors.New("requested object is unavailable")

// ErrObjectNotFound distinguishes a missing height from a temporary outage.
var ErrObjectNotFound = fmt.Errorf("%w: HTTP 404", ErrNotAvailable)

// ErrHistoryGone means that the requested state is below the source's retention floor.
var ErrHistoryGone = errors.New("history no longer retained (HTTP 410)")

var errObjectTooLarge = errors.New("read exceeds object limit")

func TemporarilyUnavailable(err error) bool {
	var n *net.OpError
	if status, ok := errors.AsType[rpc.HTTPError](err); ok {
		switch status.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, l1source.ErrReferencePending) || errors.Is(err, ErrNotAvailable) || errors.As(err, &n) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)
}

func ReadObject(ctx context.Context, url string, maxBytes int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil) // #nosec G704 -- operator-selected Prepared or source endpoint.
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req) // #nosec G704 -- operator-selected Prepared or source endpoint.
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrObjectNotFound
	}
	if resp.StatusCode == http.StatusGone {
		return nil, ErrHistoryGone
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
		return nil, ErrNotAvailable
	}
	if resp.StatusCode == 409 {
		return nil, ErrChanged
	}
	if resp.StatusCode == 400 {
		return nil, ErrCursor
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if len(b) > maxBytes {
		return nil, errObjectTooLarge
	}
	return b, err
}
