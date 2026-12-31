package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/ownersock"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
)

// In the two long-running modes, PID 1 owns every run: the built-in ticker
// and the unix-socket clients (`scan` subcommand) feed one FIFO queue served
// by one executor goroutine, so in-process mutual exclusion is the executor
// loop itself. The /cache flock inside runFclonesJob remains as the
// cross-container guard (a manual `docker run` sharing the same volume).
// The queue, socket server, and wire protocol are the scheduler library's
// trigger broker; this file wires it and owns the log wording.

// socketPath is the daemon's trigger socket, in a directory of its own that
// ownersock creates at mode 0700. /tmp is per-container tmpfs, so a stale
// file can only be our own previous life's. A package var so a test can bind
// it outside the container.
var socketPath = "/tmp/fclones-scheduler/trigger.sock"

// stampPath is where built-in mode records each scheduled scan; a package var
// so a test can keep it off /cache.
var stampPath = stampFile

// queueCapacity bounds pending requests; a full queue rejects immediately
// with a clear reason rather than queueing unboundedly.
const queueCapacity = 16

// Trigger labels for the daemon's own scheduled runs. Only these record the
// /cache stamp: a triggered run (trigger.TriggerExternal) is out-of-band and
// does not answer built-in mode's startup-freshness question.
const (
	triggerStartup  = "startup"
	triggerInterval = "interval"
)

// daemon carries the executor's dependencies.
type daemon struct {
	queue *trigger.Queue[scanRequest]
	stops stopper
	// health holds the verdict: bootDaemon writes the starting one, the
	// reporter each completed run's, and shutdown begins the drain.
	health   *health.Status
	reporter *reporter
	cfg      *config
	// stamp is the restart-surviving last-run record on /cache.
	stamp  *scheduler.Stamp
	newCmd scheduler.CommandRunner
	// nextRun is told the time the interval scheduler next starts a scan.
	nextRun func(next time.Time)
}

// runDaemon runs the two long-running modes (built-in and external): binds
// the trigger socket, sets the boot verdict, starts the executor, opens ready
// until ctx ends once the executor runs, and — in built-in mode — drives the
// interval ticker.
// Returning an error exits non-zero.
func runDaemon(ctx context.Context, cfg *config, st *health.Status, rep *reporter, ready *readiness, newCmd scheduler.CommandRunner) error {
	ln, err := ownersock.Listen(ownersock.Config{Path: socketPath})
	if err != nil {
		slog.Error("cannot bind trigger socket", "path", socketPath, "error", err)
		return err
	}

	stamp := scheduler.NewStamp(stampPath)
	builtin := cfg.Mode == modeBuiltin
	lastRun, startupDue := bootDaemon(cfg, stamp, rep, st, time.Now())

	d := &daemon{
		queue:    trigger.NewQueue[scanRequest](queueCapacity),
		health:   st,
		reporter: rep,
		cfg:      cfg,
		stamp:    stamp,
		newCmd:   newCmd,
		nextRun:  rep.metrics.setNextRun,
	}

	executorStarted, executorDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(executorDone)
		close(executorStarted)
		trigger.Execute(ctx, d.queue, d.run)
	}()

	// The broker owns the wire; the hook only supplies this app's log
	// wording.
	srv := &trigger.Server[scanRequest]{
		Queue: d.queue,
		OnAccepted: func(req scanRequest) {
			if req.Stop {
				slog.Info("scan.stop.asked")
				d.stops.stop(req.number)
				return
			}
			slog.Info("triggered scan queued")
		},
		// A stop works beside a full queue too: it empties it, and the command
		// asks again.
		OnRejected: func(req scanRequest, err error) {
			reason := "shutting down"
			if errors.Is(err, trigger.ErrFull) {
				if req.Stop {
					d.stops.stop(req.number)
					return
				}
				reason = "queue full"
			}
			slog.Warn("trigger request rejected", "reason", reason)
		},
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ctx, ln)
	}()

	// From here the kernel queues a `scan` connection, Serve accepts it and
	// the executor runs it.
	<-executorStarted
	ready.openUntil(ctx)

	tickerDone := startTicker(ctx, d, cfg.Interval, builtin, startupDue, lastRun)

	bootAttrs := []any{
		"uid", os.Getuid(), "mode", cfg.Mode, "interval", cfg.Interval,
		"target", cfg.ScanPath, "action", cfg.Action,
		"phase_timeout", cfg.PhaseTimeout, "socket", socketPath,
		"metrics_listen_addr", cfg.MetricsListenAddr,
	}
	if builtin {
		bootAttrs = append(bootAttrs, "startup_scan", startupDue)
	}
	slog.Info("container started ("+cfg.Mode.String()+" scheduling)", bootAttrs...)

	<-ctx.Done()
	slog.Info("shutting down", "cause", context.Cause(ctx))
	// Drain before the in-flight run resolves so observers see it, and to
	// block a late healthy write.
	d.health.BeginDrain()

	// Stop admission, then wait for the executor, ticker and handlers to
	// finish delivering results to everything already accepted.
	_ = ln.Close()
	d.queue.Close()
	<-executorDone
	<-tickerDone
	<-served
	slog.Info("shutdown complete")
	return nil
}

// bootDaemon sets the starting verdict and answers built-in mode's schedule:
// when the last scheduled scan that counts under CountFailed ended (zero for
// none), and whether the startup scan is due. CountFailed keeps a failed
// multi-hour scan from repeating on every restart. The verdict is the last
// completed run's, the record last_run_ok is seeded from, so the two agree; a
// due startup scan boots unhealthy.
func bootDaemon(cfg *config, schedule *scheduler.Stamp, rep *reporter, st *health.Status, now time.Time) (lastRun time.Time, startupDue bool) {
	builtin := cfg.Mode == modeBuiltin
	rec, _ := schedule.Last()
	// With no completed-run record yet, external mode is idle with nothing
	// failed and built-in mode falls back to the schedule stamp.
	healthy := !builtin || rec.OK
	if completed, known := rep.completed.Last(); known {
		healthy = completed.OK
	}
	if builtin {
		lastRun = schedule.LastRun(scheduler.CountFailed)
		startupDue = lastRun.IsZero() || now.Sub(lastRun) >= cfg.Interval
		if startupDue {
			healthy = false
		} else {
			slog.Info("startup scan skipped, a completed scan survived the restart",
				"completed", rec.Time, "healthy", healthy)
		}
	}
	st.Set(healthy)
	return lastRun, startupDue
}

// startTicker runs the built-in schedule from bootDaemon's answer: from a 1s
// interval up, the startup scan at once when startupDue, else the first scan
// one interval after lastRun; then one scan an interval after the previous one
// ended. Disabled (closed channel returned) in external mode.
func startTicker(ctx context.Context, d *daemon, interval time.Duration, enabled, startupDue bool, lastRun time.Time) <-chan struct{} {
	done := make(chan struct{})
	if !enabled {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		// From a 1s interval up (Scheduled floors below it), startupDue and
		// RunLoop's run at once both read lastRun against the interval, so a
		// due boot's first loop run is the startup scan.
		trig := triggerInterval
		if startupDue {
			trig = triggerStartup
		}
		scheduler.RunLoop(ctx, func(context.Context) {
			d.tick(trig)
			trig = triggerInterval
		}, scheduler.LoopOptions{
			Cadence:   scheduler.Scheduled(interval),
			Last:      lastRun,
			Scheduled: d.reportNextRun,
		})
	}()
	return done
}

// reportNextRun tells nextRun, when set, the time the next scan starts.
func (d *daemon) reportNextRun(next time.Time) {
	if d.nextRun != nil {
		d.nextRun(next)
	}
}

// tick submits one scheduled run and waits for its result. A rejected
// submission (queue full, or shutdown racing the tick) is logged and
// skipped: the next interval provides freshness.
func (d *daemon) tick(trig string) {
	j := trigger.NewJob(trig, newScanRequest())
	if err := d.queue.Submit(j); err != nil {
		slog.Warn("scheduled scan skipped", "trigger", trig, "reason", err)
		return
	}
	<-j.Result()
}

// run performs one request: run the scan+action job, report the outcome,
// and return the result. Runs under the shutdown-cancellable ctx on purpose:
// SIGTERM interrupts an in-flight fclones phase, and jobHealthSignal's
// interrupted-run carve-out keeps that drain from registering as a failure. A
// cross-container lock skip (ran=false, no error) performed no scan and
// reports nothing. A run that scan --stop ended counts as interrupted too: it is
// no success and no failure.
func (d *daemon) run(ctx context.Context, trig string, req scanRequest) trigger.Result {
	if req.Stop {
		return d.answerStop(req)
	}
	start := time.Now()
	runCtx, end, ok := d.stops.begin(ctx, req.number)
	if !ok {
		slog.Info("scan.stopped.waiting", "trigger", trig)
		return trigger.Result{Reason: errStoppedByHand.Error()}
	}

	rep := runFclonesJob(runCtx, d.cfg, trig, d.newCmd, d.reporter.metrics.watch)
	stopped, ctxErr := end(rep.err), ctx.Err()
	if stopped {
		ctxErr = context.Canceled
	}
	d.recordOutcome(ctxErr, &rep)

	out := trigger.Result{OK: rep.err == nil, Duration: time.Since(start)}
	switch {
	case stopped && rep.err == nil:
		out.OK, out.Reason = false, errStoppedByHand.Error()
	case !rep.ran && rep.err == nil:
		out.Reason = "skipped: scan lock held by another process sharing /cache"
	}
	return out
}

func (d *daemon) answerStop(req scanRequest) trigger.Result {
	switch found, stuck := d.stops.answer(req.number); {
	case stuck:
		return trigger.Result{Reason: reasonOutlived}
	case !found:
		return trigger.Result{OK: true, Reason: reasonNothingRan}
	default:
		return trigger.Result{OK: true}
	}
}

// recordOutcome reports a finished run through the reporter and, for the
// daemon's own scheduled runs, records the /cache stamp. markerAction decides
// which cancelled runs reach them; a cross-container lock skip reaches
// neither. A stamp write failure never affects the run: an absent record
// reads as due, costing at most one extra startup scan at the next start.
func (d *daemon) recordOutcome(ctxErr error, rep *jobReport) {
	completed, healthy := d.reporter.report(ctxErr, rep)
	if !completed {
		return
	}
	if rep.trigger != triggerStartup && rep.trigger != triggerInterval {
		return
	}
	if err := d.stamp.Record(healthy); err != nil {
		slog.Warn("cannot record the scan outcome on /cache; the next restart may repeat a scan this record would have skipped",
			"error", err)
	}
}
