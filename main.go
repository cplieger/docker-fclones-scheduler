package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cplieger/go/core/lifecycle"
	"github.com/cplieger/go/core/memlimit"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
)

// --- Main ---

// main dispatches on the first argument: `health` runs the Docker probe,
// `scan` triggers one run via the daemon's socket, and anything else
// (including no argument) runs the long-lived process that owns all runs.
func main() {
	if versionCommand(os.Args[1:], os.Stdout) {
		return
	}
	// Checked before the logger is configured because RunProbe calls os.Exit.
	if len(os.Args) > 1 && os.Args[1] == "health" {
		health.RunProbe(healthMarkerPath, health.WithMaxAge(probeLease()))
	}
	// fclones itself, beside this program, needs most of the container's memory.
	memlimit.Set(memlimit.Config{Share: 0.25})
	os.Exit(dispatch())
}

// dispatch selects the subcommand and returns the process exit code.
// Returning the code (rather than calling os.Exit here) keeps the routing
// testable and lets deferred cleanup in the daemon run before exit.
func dispatch() int {
	cmd := "daemon"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}

	switch cmd {
	case "daemon":
		// Caught before the start-up checks, so a stop during them ends the
		// start as a shutdown instead of killing the process.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := run(ctx); err != nil {
			return 1
		}
		return 0
	case "scan":
		return scanCommand(os.Args[2:])
	default:
		setupLogger()
		// Named by position, never by its text: a secret expansion can land in
		// the command slot.
		slog.Error("unknown subcommand", "position", 1, logKeyOutcome, "bad_subcommand", "valid", "daemon, scan, health, version")
		return 2
	}
}

// run is the composition root for the long-running container (the default
// no-arg command): wires dependencies and dispatches on the configured mode.
// ctx ends at a stop signal. Returning an error exits non-zero.
func run(ctx context.Context) error {
	// Constructed before bootstrap so a startup failure (e.g. /cache
	// read-only or full) still clears a stale healthy marker from a
	// SIGKILLed prior run.
	st := health.NewStatus(health.WithMarker(healthMarkerPath))
	defer st.BeginDrain()

	cfg, err := bootstrap(ctx)
	if errors.Is(err, errStartStopped) {
		return startStopped(cfg.Mode)
	}
	if err != nil {
		return err
	}

	// Safe here: this process has no scan in flight at startup, and the
	// sweep takes the cross-container lock before touching anything.
	cleanStaleReports()

	return serve(ctx, &cfg, st, &readiness{})
}

// startStopped ends a start a stop signal cut short by the mode's stop rule:
// the one-scan mode fails, since its exit code is the batch result.
func startStopped(mode runMode) error {
	if mode == modeOnce {
		slog.Warn("run-once stopped before its scan; batch run failed", logKeyOutcome, "shutdown")
		return errStartStopped
	}
	slog.Info("stopped during the start-up checks", logKeyOutcome, "shutdown")
	return nil
}

// completedStampPath is where the reporter records every completed run; a
// package var so a test can keep it off /cache.
var completedStampPath = completedStampFile

// newReporter builds the registry the metrics page serves and the reporter
// that sets it, seeded from the completed-run record on /cache. The run
// deadline's gap is the health lease.
func newReporter(cfg *config, st *health.Status) (*measure.Registry, *reporter) {
	reg := measure.NewRegistry(metricsPrefix)
	registerBuildInfo(reg)
	completed := scheduler.NewStamp(completedStampPath)
	last, known := completed.Last()
	return reg, &reporter{setHealth: st.Set, metrics: newRunMetrics(reg, cfg, last, known, time.Now()), completed: completed}
}

// serve binds the metrics listener, then dispatches on the configured mode.
// The bind comes before any run, so a bad METRICS_LISTEN_ADDR stops the
// container before it scans with no page, and it is the last step before the
// mode runs: a stop signal that landed by its end starts no run. ready is
// /readyz, which run-once opens with the ops listener.
func serve(ctx context.Context, cfg *config, st *health.Status, ready *readiness) error {
	reg, rep := newReporter(cfg, st)
	stopOps, err := serveOps(ctx, cfg, reg, newHealthz(st, cfg), ready, cfg.Mode == modeOnce)
	if err == nil {
		defer stopOps()
	}
	if ctx.Err() != nil {
		return startStopped(cfg.Mode)
	}
	if err != nil {
		slog.Error("cannot start the ops listener; refusing to start",
			"setting", "METRICS_LISTEN_ADDR", logKeyOutcome, "config_error", "error", err)
		return err
	}

	switch cfg.Mode {
	case modeOnce:
		return runOnce(ctx, rep, cfg)
	case modeBuiltin, modeExternal:
		return runDaemon(ctx, cfg, st, rep, ready, defaultCommandRunner)
	default:
		panic(fmt.Sprintf("unhandled runMode: %d", int(cfg.Mode)))
	}
}

// errStartStopped marks a start a stop signal ended: a shutdown, not a fault
// of the folder or the config.
var errStartStopped = errors.New("start stopped by a signal")

// bootstrap performs the shared startup prologue for every mode: installs
// the logger, loads and validates config, and verifies the cache directory
// is writable. Each failure is logged exactly once at the layer with the
// most context. A cache check a stop signal ended returns errStartStopped
// with the loaded config, so run can apply the mode's stop rule; a stop after
// a passing check is serve's.
func bootstrap(ctx context.Context) (config, error) {
	levelVar := setupLogger()
	lifecycle.Begin(nil, "docker-fclones-scheduler", version)

	// A setting that falls back to its default says so whatever LOG_LEVEL is.
	level := levelVar.Level()
	levelVar.Set(min(level, slog.LevelWarn))
	cfg, err := loadConfig()
	levelVar.Set(level)
	if err != nil {
		return config{}, err
	}

	if err = verifyCacheDir(ctx); err != nil {
		if ctx.Err() != nil {
			return cfg, errStartStopped
		}
		slog.Error("cache directory verification failed",
			"path", cacheDir, "uid", os.Getuid(), logKeyOutcome, "cache_error", "error", err)
		return config{}, err
	}

	return cfg, nil
}

// runOnce performs exactly one scan+action then returns (SCAN_INTERVAL=0).
// Unlike the daemon modes, every non-success outcome (exec failure, an
// interrupt mid-run, or a lock-contention skip) exits non-zero, because the
// exit code IS the batch job result.
func runOnce(ctx context.Context, rep *reporter, cfg *config) error {
	slog.Info("container started (run once)",
		"uid", os.Getuid(), "mode", cfg.Mode, "target", cfg.ScanPath, "action", cfg.Action,
		"phase_timeout", cfg.PhaseTimeout, "metrics_listen_addr", cfg.MetricsListenAddr)

	job := runFclonesJob(ctx, cfg, "once", defaultCommandRunner, rep.metrics.watch)
	rep.report(ctx.Err(), &job)
	switch outcome := classifyRunOnceOutcome(job.ran, job.err, ctx.Err()); outcome {
	case runOnceFailed:
		return job.err
	case runOnceSkipped:
		slog.Warn("run-once skipped: another process holds the scan lock; no scan ran",
			logKeyOutcome, "skipped", "lock", lockFile)
		return errors.New("run-once skipped: scan lock held by another process")
	case runOnceInterrupted:
		// The phase logged this at INFO (benign for a daemon); re-log at WARN
		// with the outcome tag so a batch failure isn't read as a clean stop.
		slog.Warn("run-once interrupted before completion; batch run failed",
			logKeyOutcome, "shutdown", "cause", context.Cause(ctx))
		return fmt.Errorf("run-once interrupted before completion: %w", context.Cause(ctx))
	case runOnceOK:
		slog.Info("run once complete", logKeyOutcome, "success")
		return nil
	default:
		panic(fmt.Sprintf("unhandled runOnceOutcome: %d", int(outcome)))
	}
}
