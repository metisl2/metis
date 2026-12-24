//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReplayCheckpointSIGTERM(t *testing.T) {
	const fifoEnv = "METIS_TEST_CHECKPOINT_REGISTRATION_FIFO"
	if fifo := os.Getenv(fifoEnv); fifo != "" {
		os.Args = []string{"metis-da", "settlement", "checkpoint", "verify",
			"--checkpoint-id", "0xc5ba85a16f1e814b89ab25326667583057fd4d102bfbde5d42a3e5f1720f4a43",
			"--ethereum-genesis-hash", "0xf70cef4759323a1d161a191dd73ce935e864a17fba95f09cbe70b26a10da9e87", "--history-version", "1",
			"--registration", fifo, "unused.json",
		}
		main()
		return
	}

	fifo := filepath.Join(t.TempDir(), "registration")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReplayCheckpointSIGTERM$")
	child.Env = append(os.Environ(), fifoEnv+"="+fifo)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()

	// A writer can open only after the CLI starts reading the registration.
	ready := time.NewTicker(time.Millisecond)
	defer ready.Stop()
	for {
		fd, err := unix.Open(fifo, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err == nil {
			defer func() { _ = unix.Close(fd) }()
			break
		}
		if !errors.Is(err, unix.ENXIO) {
			t.Fatal(err)
		}
		select {
		case <-ready.C:
		case <-ctx.Done():
			t.Fatal("checkpoint command did not start reading its input")
		}
	}

	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := child.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Fatalf("checkpoint command did not terminate on SIGTERM: %v", err)
	}
}
