package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cplieger/go/scheduler/v3/trigger"
)

// The `scan` subcommand: a thin trigger client over the scheduler library.
// The run executes inside the daemon (its logs land on the container's log
// stream); this file only submits the request and reports the result. The
// client never touches the health marker; the daemon writes it.

// scanCommand is `scan`, which starts a scan and waits for it, and
// `scan --stop`, which ends the one that runs. Anything else ends with 2, so a
// misspelled --stop starts no scan.
func scanCommand(args []string) int {
	switch {
	case len(args) == 0:
		return runClient(socketPath)
	case len(args) == 1 && args[0] == "--stop":
		return stopClient(socketPath)
	default:
		setupLogger()
		slog.Error("unknown argument for scan", logKeyOutcome, "bad_argument", "valid", "--stop, or none")
		return 2
	}
}

// stopClient ends the scan that runs in the daemon at socketPath, and those that
// wait, and returns 0 once they are over.
func stopClient(socketPath string) int {
	setupLogger()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	final, err := trigger.Submit(ctx, socketPath, scanRequest{Stop: true}, nil)
	for err == nil && final.Refusal == trigger.RefusalQueueFull && ctx.Err() == nil {
		// The daemon has ended the scan that runs, so there is room soon.
		time.Sleep(100 * time.Millisecond)
		final, err = trigger.Submit(ctx, socketPath, scanRequest{Stop: true}, nil)
	}
	if err == nil && !final.OK {
		err = errors.New(final.Reason)
	}
	if err != nil {
		slog.Error("scan not stopped", "error", err)
		return 1
	}
	if final.Reason != "" {
		slog.Info("nothing to stop", "reason", final.Reason)
		return 0
	}
	slog.Info("scan stopped")
	return 0
}

// runClient performs one triggered run via the daemon at socketPath and
// returns the process exit code: 0 on success (including the documented
// cross-container lock-skip tolerance), 1 on failure (including a rejected
// or cancelled request, or a daemon that cannot be reached).
func runClient(socketPath string) int {
	setupLogger()

	// Unbounded wait by contract; bind to the terminal so an interrupted
	// `docker exec` closes the connection instead of leaving the socket open.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	final, err := trigger.Submit(ctx, socketPath, scanRequest{}, func(ev trigger.Event) {
		switch ev.Kind {
		case trigger.EventQueued:
			slog.Info("triggered scan accepted")
		case trigger.EventStarted:
			slog.Info("triggered scan started",
				"logs", "full scan output is on the container log stream")
		case trigger.EventDone:
			// The final event is Submit's return value; finishResult logs it.
		}
	})
	switch {
	case errors.Is(err, trigger.ErrUnreachable):
		slog.Error("cannot reach the scheduler daemon",
			"path", socketPath, "error", err,
			"hint", "the daemon (PID 1) owns all runs; check the container is up and this exec runs as the container's user (the socket is owner-only)")
		return 1
	case errors.Is(err, trigger.ErrSend):
		slog.Error("cannot send scan request", "error", err)
		return 1
	case errors.Is(err, context.Canceled):
		slog.Warn("interrupted while waiting for the scan; it continues in the daemon", "hint", "scan --stop ends it")
		return 1
	case err != nil:
		slog.Error("connection lost before the run completed (daemon stopped?)", "error", err)
		return 1
	}
	return finishResult(final)
}

// finishResult logs the final outcome and maps it to the exit code.
func finishResult(ev trigger.Event) int {
	if ev.OK {
		attrs := []any{"duration_ms", ev.DurationMs}
		if ev.Reason != "" {
			attrs = append(attrs, "reason", ev.Reason)
		}
		slog.Info("triggered scan complete", attrs...)
		return 0
	}
	reason := ev.Reason
	if reason == "" {
		reason = "the run failed (see the container log stream)"
	}
	slog.Error("triggered scan failed", "duration_ms", ev.DurationMs, "reason", reason)
	return 1
}
