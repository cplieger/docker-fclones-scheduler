package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
)

// TestStartTickerDisabledInExternalMode pins that external mode runs no
// ticker: a ticker surviving into external mode would run unattended scans
// on a cadence the operator explicitly disabled, and with
// FCLONES_ACTION=remove those scans delete files.
//
// Runs in a synctest bubble because "no tick fired" is only probabilistic on
// a real clock: too short a sleep can't distinguish the invariant holding
// from a goroutine not yet scheduled.
func TestStartTickerDisabledInExternalMode(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := &daemon{queue: trigger.NewQueue[scanRequest](queueCapacity), stamp: scheduler.NewStamp(filepath.Join(t.TempDir(), "last-run"))}

		done := startTicker(t.Context(), d, time.Millisecond, false, false, time.Time{})

		select {
		case <-done:
		default:
			t.Fatal("startTicker(enabled=false) channel not already closed, want a closed channel so runDaemon's shutdown wait resolves immediately")
		}

		synctest.Sleep(20 * time.Millisecond)

		if n := len(d.queue.Jobs()); n != 0 {
			t.Errorf("%d scan requests submitted in external mode, want 0", n)
		}
	})
}

// triggerLog records the trigger label of every run a fake executor serves.
type triggerLog struct {
	mu    sync.Mutex
	trigs []string
}

func (l *triggerLog) append(trig string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.trigs = append(l.trigs, trig)
}

func (l *triggerLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.trigs)
}

// startRecordingExecutor serves d.queue with the real executor loop and a
// run callback that only records the trigger label. The queue is closed in
// cleanup so the executor exits before the bubble checks for stragglers.
func startRecordingExecutor(t *testing.T, d *daemon) *triggerLog {
	t.Helper()
	rec := &triggerLog{}
	go trigger.Execute(t.Context(), d.queue, func(_ context.Context, trig string, _ scanRequest) trigger.Result {
		rec.append(trig)
		return trigger.Result{OK: true}
	})
	t.Cleanup(d.queue.Close)
	return rec
}

// bootTicker boots d's built-in schedule as runDaemon does, from what d.stamp
// holds: bootDaemon reads the stamp and startTicker runs on its answer.
func bootTicker(t *testing.T, d *daemon, interval time.Duration) {
	t.Helper()
	cfg := &config{Mode: modeBuiltin, Interval: interval}
	rep := &reporter{completed: scheduler.NewStamp(filepath.Join(t.TempDir(), "last-completed"))}
	lastRun, due := bootDaemon(cfg, d.stamp, rep, health.NewStatus(), time.Now())
	startTicker(t.Context(), d, interval, true, due, lastRun)
}

// TestStartTickerFiresStartupScanWhenDue pins the due half of the startup
// scan: with no scheduled scan on record, one startup-labeled run fires at
// boot and the loop's later runs are labeled interval. The fake run records
// no stamp, as a lock skip does, and the next run still waits an interval.
func TestStartTickerFiresStartupScanWhenDue(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := &daemon{queue: trigger.NewQueue[scanRequest](queueCapacity), stamp: scheduler.NewStamp(filepath.Join(t.TempDir(), "last-run"))}
		rec := startRecordingExecutor(t, d)

		bootTicker(t, d, time.Hour)

		synctest.Wait()
		if got, want := rec.snapshot(), []string{triggerStartup}; !slices.Equal(got, want) {
			t.Errorf("triggers after boot = %v, want %v", got, want)
		}

		synctest.Sleep(time.Hour - time.Minute)
		if got, want := rec.snapshot(), []string{triggerStartup}; !slices.Equal(got, want) {
			t.Errorf("triggers a minute short of one interval = %v, want %v", got, want)
		}

		synctest.Sleep(2 * time.Minute)
		if got, want := rec.snapshot(), []string{triggerStartup, triggerInterval}; !slices.Equal(got, want) {
			t.Errorf("triggers a minute past one interval = %v, want %v", got, want)
		}
	})
}

// TestStartTickerSkipsStartupScanWhenNotDue pins the skip half, for a failed
// recent scan too, which CountFailed counts as the scan for its interval.
func TestStartTickerSkipsStartupScanWhenNotDue(t *testing.T) {
	t.Parallel()
	for _, ok := range []bool{true, false} {
		t.Run("last scan ok "+strconv.FormatBool(ok), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := &daemon{queue: trigger.NewQueue[scanRequest](queueCapacity), stamp: scheduler.NewStamp(filepath.Join(t.TempDir(), "last-run"))}
				if err := d.stamp.Record(ok); err != nil {
					t.Fatalf("Record: %v", err)
				}
				synctest.Sleep(20 * time.Minute)
				rec := startRecordingExecutor(t, d)

				bootTicker(t, d, time.Hour)

				synctest.Sleep(39 * time.Minute)
				if got := rec.snapshot(); len(got) != 0 {
					t.Errorf("triggers 39m after boot = %v, want none before the recorded scan is an interval old", got)
				}

				synctest.Sleep(2 * time.Minute)
				if got, want := rec.snapshot(), []string{triggerInterval}; !slices.Equal(got, want) {
					t.Errorf("triggers 41m after boot = %v, want %v", got, want)
				}
			})
		})
	}
}

// TestServeArmsTheBuiltinScheduleFromTheStamp boots built-in mode through
// serve with a scan 20 minutes old on record: the schedule arms one interval
// after that scan, so none runs at boot. Not parallel (useTempPaths).
func TestServeArmsTheBuiltinScheduleFromTheStamp(t *testing.T) {
	useTempPaths(t)
	gatedFclones(t)
	scanned := time.Now().Add(-20 * time.Minute)
	if err := os.WriteFile(stampPath, []byte(scanned.Format(time.RFC3339Nano)+" ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, &config{Mode: modeBuiltin, Interval: time.Hour, Action: actionGroup, MetricsListenAddr: addr}, health.NewStatus(), &readiness{})
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	var next float64
	for deadline := time.Now().Add(10 * time.Second); next == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("next_run_timestamp_seconds still 0 10s after serve started, want the schedule armed")
		}
		next = scrapeNextRun(client, addr)
	}
	if got, want := time.Unix(int64(next), 0).UTC(), scanned.Add(time.Hour).Truncate(time.Second).UTC(); !got.Equal(want) {
		t.Errorf("next_run_timestamp_seconds = %s, want %s, one interval after the scan on record", got, want)
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("serve after shutdown = %v, want nil", err)
	}
}

// scrapeNextRun reads next_run_timestamp_seconds from the metrics page on
// addr, or 0 when the page cannot be read.
func scrapeNextRun(client *http.Client, addr string) float64 {
	resp, err := client.Get("http://" + addr + "/metrics")
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(body)) {
		if v, ok := strings.CutPrefix(line, metricsPrefix+"_next_run_timestamp_seconds "); ok {
			f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return f
		}
	}
	return 0
}

// TestBootDaemon pins the two boot calls. The schedule stamp decides only
// built-in mode's startup scan, under scheduler.CountFailed: a fresh FAILED
// scheduled scan skips the startup scan. The verdict starts from the last
// completed run of any trigger, so a triggered run the schedule stamp never
// saw still decides it.
func TestBootDaemon(t *testing.T) {
	t.Parallel()
	const interval = time.Hour
	type rec struct {
		age time.Duration
		ok  bool
	}
	tests := []struct {
		schedule    *rec
		completed   *rec
		name        string
		mode        runMode
		wantDue     bool
		wantHealthy bool
	}{
		{name: "built-in with no record fires the startup scan and boots unhealthy", mode: modeBuiltin, wantDue: true},
		{name: "built-in fresh success skips the startup scan and boots healthy", mode: modeBuiltin, schedule: &rec{ok: true}, completed: &rec{ok: true}, wantHealthy: true},
		{name: "built-in fresh FAILED skips the startup scan and boots unhealthy", mode: modeBuiltin, schedule: &rec{}, completed: &rec{}},
		{name: "built-in stale success fires the startup scan", mode: modeBuiltin, schedule: &rec{ok: true, age: 2 * interval}, completed: &rec{ok: true, age: 2 * interval}, wantDue: true},
		{name: "built-in stale failure fires the startup scan", mode: modeBuiltin, schedule: &rec{age: 2 * interval}, wantDue: true},
		{name: "built-in scheduled success then a failed triggered run boots unhealthy", mode: modeBuiltin, schedule: &rec{ok: true}, completed: &rec{}},
		{name: "built-in scheduled failure then a good triggered run boots healthy", mode: modeBuiltin, schedule: &rec{}, completed: &rec{ok: true}, wantHealthy: true},
		{name: "built-in due startup scan boots unhealthy after a good triggered run", mode: modeBuiltin, completed: &rec{ok: true}, wantDue: true},
		{name: "built-in with only the schedule stamp boots from it", mode: modeBuiltin, schedule: &rec{ok: true}, wantHealthy: true},
		{name: "external with no completed run boots healthy", mode: modeExternal, wantHealthy: true},
		{name: "external after a failed run boots unhealthy", mode: modeExternal, completed: &rec{}},
		{name: "external after a good run boots healthy", mode: modeExternal, completed: &rec{ok: true}, wantHealthy: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			schedule := scheduler.NewStamp(filepath.Join(dir, "last-run"))
			completed := scheduler.NewStamp(filepath.Join(dir, "last-completed"))
			for _, s := range []struct {
				r     *rec
				stamp *scheduler.Stamp
			}{{tt.schedule, schedule}, {tt.completed, completed}} {
				if s.r == nil {
					continue
				}
				if err := s.stamp.Record(s.r.ok); err != nil {
					t.Fatalf("Record(%v): %v", s.r.ok, err)
				}
			}
			// Both records are written now; age them by booting later.
			age := time.Duration(0)
			for _, r := range []*rec{tt.schedule, tt.completed} {
				if r != nil {
					age = max(age, r.age)
				}
			}
			st := health.NewStatus()
			cfg := &config{Mode: tt.mode, Interval: interval}

			_, due := bootDaemon(cfg, schedule, &reporter{completed: completed}, st, time.Now().Add(age))
			if due != tt.wantDue {
				t.Errorf("bootDaemon startup due = %v, want %v", due, tt.wantDue)
			}
			if got := st.Healthy(); got != tt.wantHealthy {
				t.Errorf("bootDaemon healthy = %v, want %v", got, tt.wantHealthy)
			}
		})
	}
}

// TestBootVerdictMatchesTheRestoredLastRun pins that after a restart the
// health verdict and last_run_ok agree before any run.
func TestBootVerdictMatchesTheRestoredLastRun(t *testing.T) {
	for _, mode := range []runMode{modeExternal, modeBuiltin} {
		for _, ok := range []bool{true, false} {
			t.Run(mode.String()+" last run ok "+strconv.FormatBool(ok), func(t *testing.T) {
				dir := t.TempDir()
				prevStamp := completedStampPath
				completedStampPath = filepath.Join(dir, "last-completed")
				t.Cleanup(func() { completedStampPath = prevStamp })
				schedule := scheduler.NewStamp(filepath.Join(dir, "last-run"))
				// The schedule stamp holds the opposite verdict: a scheduled run
				// followed by a triggered one.
				if err := schedule.Record(!ok); err != nil {
					t.Fatalf("Record: %v", err)
				}
				if err := scheduler.NewStamp(completedStampPath).Record(ok); err != nil {
					t.Fatalf("Record: %v", err)
				}
				st := health.NewStatus()
				cfg := &config{Mode: mode, Interval: time.Hour}

				reg, rep := newReporter(cfg, st)
				bootDaemon(cfg, schedule, rep, st, time.Now())
				if got := st.Healthy(); got != ok {
					t.Errorf("healthy after restart = %v, want the last run's %v", got, ok)
				}
				if got := gauge(t, reg, "last_run_ok"); got != float64(flag(ok)) {
					t.Errorf("last_run_ok after restart = %v, want %d", got, flag(ok))
				}
			})
		}
	}
}

// TestStartupSkipLogsTheBootVerdict pins that the startup-skip line reports
// the verdict the daemon boots with, not the schedule stamp's: a failed
// scheduled scan followed by a good triggered run boots healthy.
func TestStartupSkipLogsTheBootVerdict(t *testing.T) {
	logs := captureLogs(t, slog.LevelInfo)
	dir := t.TempDir()
	schedule := scheduler.NewStamp(filepath.Join(dir, "last-run"))
	completed := scheduler.NewStamp(filepath.Join(dir, "last-completed"))
	if err := schedule.Record(false); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := completed.Record(true); err != nil {
		t.Fatalf("Record: %v", err)
	}
	st := health.NewStatus()
	cfg := &config{Mode: modeBuiltin, Interval: time.Hour}

	bootDaemon(cfg, schedule, &reporter{completed: completed}, st, time.Now())
	if !st.Healthy() {
		t.Fatal("boots unhealthy, want healthy from the good triggered run")
	}
	var line string
	for l := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(l, "startup scan skipped") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no startup-skip line in:\n%s", logs.String())
	}
	if !strings.Contains(line, " healthy=true") {
		t.Errorf("startup-skip line %q does not carry healthy=true", line)
	}
	if strings.Contains(line, "=false") {
		t.Errorf("startup-skip line %q logs a failing verdict beside a healthy boot", line)
	}
}

// TestDaemonRecordOutcome pins which runs reach the health verdict and the
// /cache stamp: a completed scheduled run records both with its outcome, a
// triggered run updates health only (it does not answer the startup
// freshness question), and a lock skip or a cancelled run touches neither.
func TestDaemonRecordOutcome(t *testing.T) {
	t.Parallel()
	tests := []struct {
		ctxErr      error
		runErr      error
		name        string
		trig        string
		ran         bool
		preHealthy  bool
		wantHealthy bool
		wantStamp   bool
		wantStampOK bool
	}{
		{
			name: "startup success records healthy and an ok stamp",
			trig: triggerStartup, ran: true,
			wantHealthy: true, wantStamp: true, wantStampOK: true,
		},
		{
			name: "interval failure records unhealthy and a failed stamp",
			trig: triggerInterval, ran: true, runErr: errors.New("scan failed"),
			preHealthy: true, wantStamp: true,
		},
		{
			name: "external trigger updates health but never the stamp",
			trig: trigger.External, ran: true,
			wantHealthy: true,
		},
		{
			name:       "lock skip touches neither",
			trig:       triggerInterval,
			preHealthy: true, wantHealthy: true,
		},
		{
			name: "cancelled run touches neither",
			trig: triggerStartup, ran: true, ctxErr: context.Canceled, runErr: context.Canceled,
			preHealthy: true, wantHealthy: true,
		},
		{
			name: "cancelled run with a surviving group records a failure",
			trig: triggerStartup, ran: true, ctxErr: context.Canceled,
			runErr:     fmt.Errorf("scan exec failed: %w", fmt.Errorf("%w: %w", scheduler.ErrGroupSurvived, context.Canceled)),
			preHealthy: true, wantStamp: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			st := health.NewStatus()
			st.Set(tt.preHealthy)
			d := &daemon{
				health:   st,
				reporter: testReporter(t, st),
				stamp:    scheduler.NewStamp(filepath.Join(dir, "last-run")),
			}

			rep := jobReport{trigger: tt.trig, ran: tt.ran, err: tt.runErr, result: resultSuccess}
			if tt.runErr != nil {
				rep.result = resultExecError
			}
			d.recordOutcome(tt.ctxErr, &rep)

			if got := st.Healthy(); got != tt.wantHealthy {
				t.Errorf("recordOutcome(%q) healthy = %v, want %v", tt.trig, got, tt.wantHealthy)
			}
			rec, known := d.stamp.Last()
			if known != tt.wantStamp {
				t.Errorf("recordOutcome(%q) stamp recorded = %v, want %v", tt.trig, known, tt.wantStamp)
			}
			if known && rec.OK != tt.wantStampOK {
				t.Errorf("recordOutcome(%q) stamp OK = %v, want %v", tt.trig, rec.OK, tt.wantStampOK)
			}
		})
	}
}

// A stamp write failure warns and demotes nothing: the verdict keeps the
// run's real outcome, and the absent record merely reads as due at the next
// boot. Swaps the process-global logger, so no t.Parallel.
func TestDaemonRecordOutcomeStampWriteFailureWarns(t *testing.T) {
	logs := captureLogs(t, slog.LevelInfo)

	dir := t.TempDir()
	st := health.NewStatus()
	d := &daemon{
		health:   st,
		reporter: testReporter(t, st),
		stamp:    scheduler.NewStamp(filepath.Join(dir, "missing-dir", "last-run")),
	}

	d.recordOutcome(nil, &jobReport{trigger: triggerInterval, ran: true, result: resultSuccess})

	if !st.Healthy() {
		t.Error("healthy = false after a stamp write failure, want true (the failure must not demote the run)")
	}
	got := logs.String()
	if !strings.Contains(got, "level=WARN") || !strings.Contains(got, "cannot record the scan outcome") {
		t.Errorf("stamp write failure logged %q, want a WARN carrying \"cannot record the scan outcome\"", got)
	}
}

// nextRunLog records every time startTicker reports as the next scheduled run.
type nextRunLog struct {
	mu   sync.Mutex
	runs []time.Time
}

func (l *nextRunLog) report(next time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.runs = append(l.runs, next)
}

func (l *nextRunLog) snapshot() []time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.runs)
}

// TestStartTickerReportsTheNextRun pins the next-run report the Next run tile
// reads: a due startup scan reports now, then each arm of the interval loop
// reports the time its scan starts; a scan that ended 20 minutes before boot
// reports one interval after it; external mode reports nothing.
func TestStartTickerReportsTheNextRun(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name             string
		enabled, recent  bool
		boot, afterOneHr []time.Duration
	}{
		{
			name: "startup due", enabled: true,
			boot: []time.Duration{0, time.Hour}, afterOneHr: []time.Duration{0, time.Hour, 2 * time.Hour},
		},
		{
			name: "startup not due", enabled: true, recent: true,
			boot: []time.Duration{40 * time.Minute}, afterOneHr: []time.Duration{40 * time.Minute, 100 * time.Minute},
		},
		{name: "external mode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				log := &nextRunLog{}
				d := &daemon{
					queue: trigger.NewQueue[scanRequest](queueCapacity), nextRun: log.report,
					stamp: scheduler.NewStamp(filepath.Join(t.TempDir(), "last-run")),
				}
				if tt.recent {
					if err := d.stamp.Record(true); err != nil {
						t.Fatalf("Record: %v", err)
					}
					synctest.Sleep(20 * time.Minute)
				}
				startRecordingExecutor(t, d)
				t0 := time.Now()
				at := func(ds []time.Duration) []time.Time {
					out := make([]time.Time, len(ds))
					for i, d := range ds {
						out[i] = t0.Add(d)
					}
					return out
				}

				if tt.enabled {
					bootTicker(t, d, time.Hour)
				} else {
					startTicker(t.Context(), d, time.Hour, false, false, time.Time{})
				}
				synctest.Wait()
				if got, want := log.snapshot(), at(tt.boot); !slices.EqualFunc(got, want, time.Time.Equal) {
					t.Errorf("next runs reported at boot = %v, want %v", got, want)
				}

				synctest.Sleep(time.Hour + time.Minute)
				if got, want := log.snapshot(), at(tt.afterOneHr); !slices.EqualFunc(got, want, time.Time.Equal) {
					t.Errorf("next runs reported after one interval = %v, want %v", got, want)
				}
			})
		})
	}
}
