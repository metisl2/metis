package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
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
	if err = publication.EnsureStagingDir(c.Inbox); err != nil {
		return err
	}

	for {
		err = proofCycle(ctx, c, index, ledger, image, stores, &monitor)
		err = errors.Join(err, monitor.write(c, index, err))
		if once {
			return err
		}
		if err != nil {
			log.Printf("proof service: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

func serveCommand() *cobra.Command {
	var file string
	var interval, workTimeout time.Duration
	var once bool
	cmd := &cobra.Command{Use: "serve", Short: "Run proof publication, authorized execution, or both", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := jsonfile.Read[struct {
			Proof     *proofConfig
			Execution *struct{ Config, Permission string }
		}](file)
		if err != nil {
			return err
		}
		if interval <= 0 || workTimeout <= 0 || (cfg.Proof == nil && cfg.Execution == nil) {
			return errors.New("select at least one service and positive polling and work durations")
		}
		if cfg.Execution != nil && (cfg.Execution.Config == "" || cfg.Execution.Permission == "") {
			return errors.New("missing execution configuration or spending permission")
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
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
				executionErr = executionLoop(ctx, cfg.Execution.Config, cfg.Execution.Permission, interval, workTimeout, once)
			})
		}
		wg.Wait()
		return errors.Join(proofErr, executionErr)
	}}
	cmd.Flags().StringVar(&file, "config", "", "Service configuration JSON")
	_ = cmd.MarkFlagRequired("config")
	cmd.Flags().DurationVar(&interval, "interval", time.Second*5, "Interval between synchronization and due-task scans")
	cmd.Flags().DurationVar(&workTimeout, "work-timeout", 5*time.Minute, "Maximum time for one index sync, evidence notification, root publication or account cycle")
	cmd.Flags().BoolVar(&once, "once", false, "Run one synchronization and dispatch cycle")
	return cmd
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

func proofCycle(ctx context.Context, c proofConfig, index *indexer.Index, ledger *pebble.DB, image *genesis.Image, stores [2]publication.Store, monitor *proofMonitor) error {
	// A lagging node must not prevent publication from an already installed height.
	var failures []error
	syncCtx, stop := context.WithTimeout(ctx, c.workTimeout)
	syncErr := syncProofIndex(syncCtx, c, index, image)
	stop()
	if syncErr != nil {
		failures = append(failures, syncErr)
	} else {
		monitor.synced()
	}
	if c.EvidenceWork != "" {
		if err := stageDemands(ctx, c, image, index, ledger); err != nil {
			failures = append(failures, err)
		}
	}
	now := time.Now()
	failures = append(failures, intakeTasks(c, ledger, now))
	err := publication.Drain(ctx, ledger, now, func(ctx context.Context, t publication.Task) error {
		jobCtx, cancel := context.WithTimeout(ctx, c.workTimeout)
		defer cancel()
		if err := publication.Publish(jobCtx, index, t.Height, t.Stage, t.Manifest, ledger, stores, false, frozenRoute(c.routeWork(), image)); err != nil {
			return err
		}
		log.Printf("published RootRef %s at H%d", t.Manifest.RootRef, t.Height)
		return nil
	})
	return errors.Join(append(failures, err)...)
}

func executionLoop(ctx context.Context, config, permission string, interval, workTimeout time.Duration, once bool) error {
	settings, err := jsonfile.Read[scheduler.Configuration](config)
	if err != nil {
		return err
	}
	if !once && interval > time.Duration(settings.MaxRetrySeconds)*time.Second {
		return errors.New("MaxRetrySeconds must cover the execution scan interval")
	}
	var failures uint8
	for ctx.Err() == nil {
		jobCtx, cancel := context.WithTimeout(ctx, workTimeout)
		err := runTransactions(jobCtx, config, permission, nil, false, false)
		cancel()
		if err != nil {
			log.Printf("execution service: %v", err)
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
