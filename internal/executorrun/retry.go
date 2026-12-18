package executorrun

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/scheduler"
)

func retryableIO(err error) bool {
	var op *net.OpError
	if httpErr, ok := errors.AsType[rpc.HTTPError](err); ok {
		return httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode/100 == 5
	}
	if remote, ok := errors.AsType[rpc.Error](err); ok {
		return remote.ErrorCode() == -32002 || remote.ErrorCode() == -32603
	}
	return errors.As(err, &op) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.EIO) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, rpc.ErrClientQuit)
}

// Equal jitter keeps each delay within the upper half of its exponential window.
func retryDelay(base, limit time.Duration, failures uint8, draw func(int64) int64) time.Duration {
	window := min(base, limit)
	for n := uint8(0); n < failures && window < limit; n++ {
		window += min(window, limit-window)
	}
	half := window / 2
	return window - half + time.Duration(draw(int64(half)+1))
}
func executionDelay(err error, interval time.Duration, maxSeconds uint32, failures *uint8) time.Duration {
	if !retryableIO(err) {
		*failures = 0
		return interval
	}
	limit := time.Duration(maxSeconds) * time.Second
	delay := retryDelay(interval, limit, *failures, rand.Int64N)
	*failures = scheduler.NextFailureCount(*failures)
	return delay
}
func (round *scanRound) retryIO(job candidate) error {
	next := round.ioRetryAt(job.item.Failures)
	// A frozen batch replays as a unit, even when the scan window only
	// returned one of its rows. Keep its replay deadline and due keys together.
	if job.item.TransactionNonce != nil && *job.item.TransactionNonce == round.nonce {
		if round.nonceBlocked {
			return nil // Observation must preserve the unresolved nonce's deadline.
		}
		frozen, err := round.queue.ReservedBatch(round.nonce)
		if err != nil {
			return err
		}
		for _, member := range frozen {
			if member.Domain == job.root.SourceDomain && member.Due.Nonce == job.item.Nonce && member.Due.At == job.item.At {
				if !member.Due.ReadyAt(round.now) {
					return nil
				}
				if err := round.queue.RetryBatch(round.nonce, next); err != nil {
					return err
				}
				round.batchRetried = true
				return nil
			}
		}
	}
	return round.queue.Retry(job.root.SourceDomain, job.item, next)
}
func (round *scanRound) ioRetryAt(failures uint8) time.Time {
	cfg := round.cfg
	return time.Now().Add(retryDelay(time.Duration(cfg.Indexed.RetrySeconds)*time.Second, time.Duration(cfg.MaxRetrySeconds)*time.Second, failures, rand.Int64N))
}
