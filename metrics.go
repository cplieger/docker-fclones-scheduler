package main

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
)

// metricsPrefix names every series on the metrics page.
const metricsPrefix = "fclones_scheduler"

// version is the release this binary is, stamped by the Dockerfile's
// BUILD_VERSION build argument; an unstamped build reports "dev".
var version = "dev"

// The two phases of a run, as log lines and the phase label name them.
const (
	phaseScan   = "scan"
	phaseAction = "action"
)

// keyResult names how a run ended, as a record field and a label.
const keyResult = "result"

// runResults and phases are the declared values of the result and phase
// labels: recording a value missing from its list panics.
var (
	runResults = []runResult{
		resultSuccess, resultExecError, resultTimeout, resultDecodeError,
		resultActionNoOp, resultStartError, resultLockError,
	}
	phases = []string{phaseScan, phaseAction}
)

// runMetrics are the series each completed run sets.
type runMetrics struct {
	runs              *measure.LabeledCounter
	lastResult        *measure.LabeledGauge
	phaseDuration     *measure.LabeledGauge
	info              *measure.LabeledGauge
	lastOK            *measure.Gauge
	lastRun           *measure.Gauge
	lastSuccess       *measure.Gauge
	groups            *measure.Gauge
	duplicateFiles    *measure.Gauge
	redundantBytes    *measure.Gauge
	summaryRecognized *measure.Gauge
	filesProcessed    *measure.Counter
	reclaimedBytes    *measure.Counter
	deadline          *measure.Gauge
	next              *measure.Gauge
	// gap is the health lease: a success dates the deadline this far ahead.
	gap time.Duration
}

// newRunMetrics registers the run series on reg, where measure seeds every
// declared result and phase at 0, and sets the last run's time, verdict and,
// when it succeeded, the success time from last, the record of the last
// completed run that survived a restart. The run deadline starts one health
// lease after that success, or after start when there is none.
func newRunMetrics(reg *measure.Registry, cfg *config, last scheduler.RunRecord, known bool, start time.Time) *runMetrics {
	results := make([]string, 0, len(runResults))
	for _, r := range runResults {
		results = append(results, string(r))
	}
	m := &runMetrics{
		runs: measure.NewLabeledCounter("runs_total",
			"Completed runs by how they ended.", measure.UnitCount, []string{keyResult},
			measure.WithValues(keyResult, results...)),
		lastResult: measure.NewLabeledGauge("last_run_result",
			"1 for how the last completed run ended, 0 for the other results.", measure.UnitNone, []string{keyResult},
			measure.WithValues(keyResult, results...)),
		phaseDuration: measure.NewLabeledGauge("phase_duration_seconds",
			"How long the phase took the last time it ran.", measure.UnitSeconds, []string{"phase"},
			measure.WithValues("phase", phases...)),
		info: measure.NewLabeledGauge("info",
			"Always 1; the labels name the scheduling mode and the configured action.", measure.UnitNone, []string{"mode", phaseAction}),
		lastOK: measure.NewGauge("last_run_ok",
			"1 when the last completed run succeeded, else 0.", measure.UnitNone),
		lastRun: measure.NewGauge("last_run_timestamp_seconds",
			"Unix time the last run completed, read back from /cache after a restart; 0 before the first.", measure.UnitSeconds),
		lastSuccess: measure.NewGauge("last_success_timestamp_seconds",
			"Unix time the last run succeeded; 0 until a success is known since the record on /cache.", measure.UnitSeconds),
		groups: measure.NewGauge("duplicate_groups",
			"Duplicate groups in the last decoded scan report.", measure.UnitCount),
		duplicateFiles: measure.NewGauge("duplicate_files",
			"Duplicate files, keepers excluded, in the last decoded scan report.", measure.UnitCount),
		redundantBytes: measure.NewGauge("redundant_bytes",
			"Bytes the duplicates in the last decoded scan report take up.", measure.UnitBytes),
		summaryRecognized: measure.NewGauge("action_summary_recognized",
			"0 when the last action's summary line was not recognized, else 1.", measure.UnitNone),
		filesProcessed: measure.NewCounter("files_processed_total",
			"Duplicate files the actions processed, from their summary lines.", measure.UnitCount),
		reclaimedBytes: measure.NewCounter("reclaimed_bytes_total",
			"Bytes the actions reclaimed, from fclones' rounded summary; an upper bound for dedupe.", measure.UnitBytes),
		deadline: measure.NewGauge("run_deadline_timestamp_seconds",
			"Unix time by which the next successful run is due; 0 in external and run-once modes and with SCAN_TIMEOUT=0.", measure.UnitSeconds),
		next: measure.NewGauge("next_run_timestamp_seconds",
			"Unix time the interval scheduler next starts a scan; 0 in external and run-once modes.", measure.UnitSeconds),
		gap: healthLease(cfg.Mode, cfg.Interval, cfg.PhaseTimeout),
	}
	reg.MustRegister(m.runs, m.lastResult, m.phaseDuration, m.info, m.lastOK, m.lastRun,
		m.lastSuccess, m.groups, m.duplicateFiles, m.redundantBytes, m.summaryRecognized,
		m.filesProcessed, m.reclaimedBytes, m.deadline, m.next)
	m.summaryRecognized.Set(1)
	m.info.Set(1, cfg.Mode.String(), cfg.Action.String())
	lastSuccess := start
	if known {
		m.lastRun.Set(unixSeconds(last.Time))
		m.lastOK.Set(float64(flag(last.OK)))
		if last.OK {
			m.lastSuccess.Set(unixSeconds(last.Time))
			lastSuccess = last.Time
		}
	}
	m.setDeadline(lastSuccess)
	return m
}

// setNextRun records at as the time the interval scheduler next starts a scan.
func (m *runMetrics) setNextRun(at time.Time) {
	m.next.Set(unixSeconds(at))
}

// setDeadline dates the run deadline one gap after a success at
// lastSuccess; with no gap it stays 0.
func (m *runMetrics) setDeadline(lastSuccess time.Time) {
	if m.gap > 0 {
		m.deadline.Set(unixSeconds(lastSuccess.Add(m.gap)))
	}
}

// registerBuildInfo serves build_info at 1, labelled with the release this
// process runs, for a query to join on.
func registerBuildInfo(reg *measure.Registry) {
	info := measure.NewLabeledGauge("build_info",
		"Always 1; the version label is the release this process runs.", measure.UnitNone, []string{"version"})
	reg.MustRegister(info)
	info.Set(1, version)
}

func unixSeconds(t time.Time) float64 {
	return float64(t.Unix())
}

// observe sets the series from one completed run, the values its run finished
// record carries.
func (m *runMetrics) observe(rep *jobReport, ok bool, at time.Time) {
	m.runs.Add(1, string(rep.result))
	for _, r := range runResults {
		m.lastResult.Set(float64(flag(r == rep.result)), string(r))
	}
	m.lastOK.Set(float64(flag(ok)))
	m.lastRun.Set(unixSeconds(at))
	if ok {
		m.lastSuccess.Set(unixSeconds(at))
		m.setDeadline(at)
	}
	if rep.scanRan {
		m.phaseDuration.Set(rep.scanDuration.Seconds(), phaseScan)
	}
	if rep.scan != nil {
		m.groups.Set(float64(rep.scan.groups))
		m.duplicateFiles.Set(float64(rep.scan.duplicateFiles))
		m.redundantBytes.Set(float64(rep.scan.redundantBytes))
	}
	if rep.action == nil {
		return
	}
	if rep.action.ran {
		m.phaseDuration.Set(rep.action.duration.Seconds(), phaseAction)
	}
	if rep.action.summarized {
		m.summaryRecognized.Set(float64(flag(summaryRecognized(rep.action.summary))))
		m.filesProcessed.Add(int64(rep.action.summary.Files))
		m.reclaimedBytes.Add(rep.action.summary.ReclaimedBytes)
	}
}

// serveOps binds the ops listener and serves reg's page, healthz and ready on
// it until ctx ends; stop cancels the server and waits until it has shut down.
// With openReady, ready opens once the bind succeeds, before serving starts, and
// closes at the cancel that starts the drain. An empty METRICS_LISTEN_ADDR opens
// no listener. A bind or host-list failure is logged once and returned so the
// container refuses to start rather than run with no page.
func serveOps(ctx context.Context, cfg *config, reg *measure.Registry, healthz http.Handler, ready *readiness, openReady bool) (stop func(), err error) {
	ops, err := httpserver.ListenOps(ctx, httpserver.OpsConfig{
		Metrics:      reg.Handler(),
		Healthz:      healthz,
		Readyz:       ready,
		Setting:      "METRICS_LISTEN_ADDR",
		Addr:         cfg.MetricsListenAddr,
		HostsSetting: "ALLOWED_HOSTS",
		Hosts:        cfg.AllowedHosts,
	})
	if err != nil {
		slog.Error("cannot start the ops listener; refusing to start",
			"setting", opsFailingSetting(cfg), logKeyOutcome, "config_error", "error", err)
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	if openReady {
		ready.openUntil(ctx)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := httpserver.RunWithOps(ctx, ops); err != nil {
			slog.Error("ops listener stopped", "setting", "METRICS_LISTEN_ADDR", "error", err)
		}
	}()
	return func() {
		cancel()
		<-done
	}, nil
}

// opsFailingSetting names the variable a ListenOps refusal came from.
// ListenOps checks ALLOWED_HOSTS before it binds and returns no typed error,
// so a host list ParseHostList refuses is the cause; otherwise the address
// failed to bind.
func opsFailingSetting(cfg *config) string {
	if _, invalid := httpserver.ParseHostList(cfg.AllowedHosts); len(invalid) > 0 {
		return "ALLOWED_HOSTS"
	}
	return "METRICS_LISTEN_ADDR"
}
