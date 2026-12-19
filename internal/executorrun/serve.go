package executorrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/txmanager"
)

type proofConfig struct {
	workTimeout                                                        time.Duration
	StatusFile                                                         string
	Database, Inbox, EvidenceWork, Network, Contracts, RPC, ArchiveRPC string
	Stores                                                             replicas
	CollectSeconds                                                     int
}

func runProofService(ctx context.Context, c proofConfig, interval time.Duration, once bool) error {
	if c.CollectSeconds < 0 || c.Inbox == "" || c.Database == "" || c.RPC == "" {
		return errors.New("incomplete proof service configuration")
	}
	image, err := genesis.BuildApproved(c.Network, c.Contracts)
	if err != nil {
		return err
	}
	index, err := indexer.Open(c.Database)
	if err != nil {
		return err
	}
	defer func() { _ = index.Close() }()
	var monitor proofMonitor
	stores, ledger, err := c.Stores.open(ctx, c.Database)
	if err != nil {
		return errors.Join(err, monitor.write(c, index, err))
	}
	defer func() { _ = ledger.Close() }()
	// The inbox-only service has no live Dispatcher worker. Its primary
	// sync validates the source and bridge configuration at the Genesis head.
	if _, ok := image.AcceptedRoute(); c.EvidenceWork != "" && !ok {
		err := errors.New("missing Genesis bridge configuration")
		return errors.Join(err, monitor.write(c, index, err))
	}
	if err = publication.EnsureStagingDir(c.Inbox); err != nil {
		return err
	}

	return runPublication(ctx, c, index, ledger, image, stores, &monitor, interval, once)
}

// Sync, live discovery and archival have separate retry schedules. An archive
// repair or an unavailable L1 must not monopolize the other workers.
func runPublication(ctx context.Context, c proofConfig, index *indexer.Index, ledger *pebble.DB, image *genesis.Image, stores [2]publication.Store, monitor *proofMonitor, interval time.Duration, once bool) error {
	jobs := []func(context.Context) error{
		func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, c.workTimeout)
			defer cancel()
			if err := checkConflict(ledger); err != nil {
				return err
			}
			return syncProofIndex(ctx, c, index, image)
		},
	}
	if c.EvidenceWork != "" {
		jobs = append(jobs, func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, c.workTimeout)
			defer cancel()
			return liveCycle(ctx, c, image, index, ledger, stores)
		})
	}
	jobs = append(jobs, func(ctx context.Context) error {
		return archiveCycle(ctx, c, index, ledger, image, stores)
	})
	var mu sync.Mutex
	failures := make([]error, len(jobs))
	run := func(i int) error {
		err := jobs[i](ctx)
		mu.Lock()
		defer mu.Unlock()
		if i == 0 && err == nil {
			monitor.synced()
		}
		failures[i] = err
		return errors.Join(err, monitor.write(c, index, errors.Join(failures...)))
	}
	if once {
		var errs []error
		for i := range jobs {
			err := run(i)
			errs = append(errs, err)
			if errors.Is(err, l1source.ErrFinalityConflict) {
				break
			}
		}
		return errors.Join(errs...)
	}
	var wg sync.WaitGroup
	for i := range jobs {
		wg.Go(func() {
			for ctx.Err() == nil {
				if err := run(i); err != nil {
					log.Printf("proof service: %v", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(interval):
				}
			}
		})
	}
	wg.Wait()
	return nil
}

var conflictKey = []byte("native-conflict")

func stopPublication(db *pebble.DB, evidence string, cause error) error {
	err := fmt.Errorf("%s: %w", evidence, cause)
	return errors.Join(err, db.Set(conflictKey, []byte(err.Error()), pebble.Sync))
}

func checkConflict(db *pebble.DB) error {
	detail, closer, err := db.Get(conflictKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()
	return fmt.Errorf("%w: %s", l1source.ErrFinalityConflict, detail)
}

func Run(ctx context.Context, out, diagnostics io.Writer, file, permission string, interval, workTimeout time.Duration, once bool) error {
	cfg, err := loadService(file)
	if err != nil {
		return err
	}
	if interval <= 0 || workTimeout <= 0 || (cfg.Proof == nil && cfg.Execution == nil) {
		return errors.New("select at least one service and positive polling and work durations")
	}
	if cfg.Execution != nil && cfg.Execution.Config == "" {
		return errors.New("missing execution configuration or spending permission")
	}
	var wg sync.WaitGroup
	var proofErr, executionErr error
	if cfg.Proof != nil {
		cfg.Proof.workTimeout = workTimeout
		wg.Go(func() {
			proofErr = runProofService(ctx, *cfg.Proof, interval, once)
			if proofErr != nil {
				log.Printf("proof service stopped: %v", proofErr)
			}
		})
	}
	if cfg.Execution != nil {
		wg.Go(func() {
			executionErr = executionLoop(ctx, out, diagnostics, cfg.Execution.Config, permission, interval, workTimeout, once)
			if executionErr != nil && ctx.Err() == nil && cfg.Proof != nil {
				_, _ = fmt.Fprintf(diagnostics, "execution service stopped: %s\n", txmanager.Reason(executionErr))
			}
		})
	}
	wg.Wait()
	return errors.Join(proofErr, executionErr)
}

func syncProofIndex(ctx context.Context, c proofConfig, index *indexer.Index, image *genesis.Image) error {
	node, err := rpc.DialContext(ctx, c.RPC)
	if err != nil {
		return err
	}
	defer node.Close()
	var archive *rpc.Client
	if c.ArchiveRPC != "" {
		archive, err = rpc.DialContext(ctx, c.ArchiveRPC)
		if err != nil {
			return err
		}
		defer archive.Close()
	}
	_, err = index.Sync(ctx, image, node, archive)
	return err
}

func intakeTasks(c proofConfig, ledger *pebble.DB, now time.Time) error {
	var failures []error
	files, err := os.ReadDir(c.Inbox)
	if err != nil {
		return err
	}

	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(c.Inbox, file.Name())
		t, err := jsonfile.Read[publication.Task](path)
		if err == nil && file.Name() != t.Manifest.RootRef.Hex()+".json" {
			err = errors.New("RootRef differs from inbox key")
		}
		if err == nil {
			err = publication.Observe(ledger, t, now, time.Duration(c.CollectSeconds)*time.Second)
		}
		if err == nil {
			err = os.Remove(path)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("publication intake %s: %w", file.Name(), err))
		}
	}

	return errors.Join(failures...)
}

func archiveCycle(ctx context.Context, c proofConfig, index *indexer.Index, ledger *pebble.DB, image *genesis.Image, stores [2]publication.Store) error {
	var failures []error
	if err := checkConflict(ledger); err != nil {
		return err
	}
	if c.EvidenceWork != "" {
		if err := stageDemands(ctx, c, image, index, ledger); err != nil {
			if errors.Is(err, l1source.ErrFinalityConflict) {
				return err
			}
			failures = append(failures, err)
		}
	}
	now := time.Now()
	failures = append(failures, promoteLive(ledger), intakeTasks(c, ledger, now))
	err := publication.Drain(ctx, ledger, now, func(ctx context.Context, t publication.Task) error {
		jobCtx, cancel := context.WithTimeout(ctx, c.workTimeout)
		defer cancel()
		if err := publication.Publish(jobCtx, index, t.Height, t.Stage, t.Manifest, ledger, stores, false, frozenRoute(c.routeWork(), image)); err != nil {
			if errors.Is(err, l1source.ErrFinalityConflict) {
				return stopPublication(ledger, t.Manifest.RootRef.Hex(), err)
			}
			return err
		}
		log.Printf("published RootRef %s at H%d", t.Manifest.RootRef, t.Height)
		return nil
	})
	return errors.Join(append(failures, err)...)
}

func executionLoop(ctx context.Context, out, diagnostics io.Writer, config, permission string, interval, workTimeout time.Duration, once bool) error {
	settings, err := jsonfile.Strict[scheduler.Configuration](config)
	if err != nil {
		return err
	}

	w := worker{cfg: settings, permit: permission, out: out, diagnostics: diagnostics}
	if err := w.open(ctx); err != nil {
		return err
	}
	defer w.client.Close()
	defer func() { _ = w.manager.Close() }()
	path := settings.StatusFile
	if path == "" {
		path = settings.JournalRoot + ".status.json"
	}
	w.monitor, err = telemetry.StartWorker(settings.MetricsListen, path, "executor")
	if err != nil {
		return err
	}
	defer w.monitor.Close()
	if settings.Recovery.PollInterval != "" {
		interval = w.manager.Policy.PollInterval
	}
	if !once {
		if interval > time.Duration(settings.MaxRetrySeconds)*time.Second {
			return errors.New("MaxRetrySeconds must cover the execution scan interval")
		}
		w.manager.Policy.PollInterval = interval
		w.monitor.WatchBalance(ctx, w.manager.Policy, func(ctx context.Context) (*big.Int, error) {
			_, v, e := w.head(ctx)
			if e != nil {
				return nil, e
			}
			return w.client.BalanceAtHash(ctx, settings.Domain.Sender, v.Block.Hash())
		})
	}
	var failures uint8
	for ctx.Err() == nil {
		jobCtx, cancel := context.WithTimeout(ctx, workTimeout)
		err := w.cycle(jobCtx)
		cancel()
		// A stop signal can interrupt an RPC midway through the poll.
		// Keep one-shot failures and per-cycle timeouts visible.
		if !once && ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) {
			return nil
		}
		if err != nil {
			log.Printf("execution service: %s", txmanager.Reason(err))
		}
		if once {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(executionDelay(err, interval, settings.MaxRetrySeconds, &failures)):
		}
	}
	return nil
}

type serviceConfig struct {
	Proof     *proofConfig
	Execution *struct{ Config string }
}

func loadService(file string) (serviceConfig, error) {
	cfg, err := jsonfile.Read[serviceConfig](file)
	if err != nil {
		return cfg, err
	}
	if cfg.Execution == nil && cfg.Proof == nil {
		cfg.Execution = &struct{ Config string }{file}
		return cfg, nil
	}
	return jsonfile.Strict[serviceConfig](file)
}
