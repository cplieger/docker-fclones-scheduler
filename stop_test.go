package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
)

// startStoppable runs a whole daemon with an outside schedule, whose fclones takes
// ten minutes, and waits until its socket answers. begun counts the scans it starts.
func startStoppable(t *testing.T) (st *health.Status, begun *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	socket, lock, reports, stamp := socketPath, scanLockPath, reportDir, stampPath
	socketPath, scanLockPath, reportDir, stampPath = filepath.Join(dir, "s", "t.sock"), filepath.Join(dir, "lock"), dir, filepath.Join(dir, "stamp")
	st, begun = health.NewStatus(), new(atomic.Int32)
	sleeps := fakeFclones("sleep 600", "")
	fclones := func(ctx context.Context, name string, args ...string) *scheduler.Command {
		begun.Add(1)
		return sleeps(ctx, name, args...)
	}
	cfg := &config{Mode: modeExternal, Action: actionRemove, ScanPath: dir, PhaseTimeout: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runDaemon(ctx, cfg, st, testReporter(t, st), &readiness{}, fclones) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("runDaemon = %v", err)
		}
		socketPath, scanLockPath, reportDir, stampPath = socket, lock, reports, stamp
	})
	waitUntil(t, "the socket is there", func() bool {
		_, err := os.Stat(socketPath)
		return err == nil
	})
	return st, begun
}

func waitUntil(t *testing.T, what string, is func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within 10 seconds: %s", what)
		}
	}
}

// askScan asks for a scan as the command does, returns once it is queued, and sends
// how it ended.
func askScan(t *testing.T) (ended <-chan trigger.Event) {
	t.Helper()
	queued, over := make(chan struct{}), make(chan trigger.Event, 1)
	go func() {
		final, err := trigger.Submit(t.Context(), socketPath, scanRequest{}, func(ev trigger.Event) {
			if ev.Kind == trigger.EventQueued {
				close(queued)
			}
		})
		if err != nil {
			t.Errorf("scan: %v", err)
		}
		over <- final
	}()
	<-queued
	return over
}

// TestScanStopEndsTheScanThatRunsAndThoseThatWait is the whole way: three commands
// beside one daemon.
func TestScanStopEndsTheScanThatRunsAndThoseThatWait(t *testing.T) {
	out := stderrOf(t, func() {
		setupLogger()
		st, begun := startStoppable(t)
		runs := askScan(t)
		waitUntil(t, "the first scan runs", func() bool { return begun.Load() == 1 })
		waits := askScan(t)

		if code := stopClient(socketPath); code != 0 {
			t.Errorf("scan --stop = %d, want 0", code)
		}
		for _, ended := range []<-chan trigger.Event{runs, waits} {
			if ev := <-ended; ev.OK || ev.Reason != errStoppedByHand.Error() {
				t.Errorf("a stopped scan ended with %+v, want not OK: its work was not done", ev)
			}
		}
		if n := begun.Load(); n != 1 {
			t.Errorf("scans started = %d, want 1: the one that waited must not begin", n)
		}
		if !st.Healthy() {
			t.Error("a stopped scan made the container unhealthy")
		}

		// The next scan runs as ever.
		next := askScan(t)
		waitUntil(t, "the next scan runs", func() bool { return begun.Load() == 2 })
		if code := stopClient(socketPath); code != 0 {
			t.Errorf("a second scan --stop = %d, want 0", code)
		}
		<-next
	})
	for _, want := range []string{"scan interrupted", errStoppedByHand.Error(), "scan.stopped.waiting", "scan stopped"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log does not hold %q:\n%s", want, out)
		}
	}
	for _, never := range []string{runFinishedMsg, "level=ERROR"} {
		if strings.Contains(out, never) {
			t.Errorf("the log holds %q, so a stopped scan was told as finished or failed:\n%s", never, out)
		}
	}
}

func TestScanStopWithNothingRunning(t *testing.T) {
	out := stderrOf(t, func() {
		startStoppable(t)
		if code := stopClient(socketPath); code != 0 {
			t.Errorf("scan --stop = %d, want 0", code)
		}
	})
	if !strings.Contains(out, reasonNothingRan) {
		t.Errorf("the log does not say that nothing ran:\n%s", out)
	}
	if code := stopClient(filepath.Join(t.TempDir(), "absent.sock")); code != 1 {
		t.Errorf("scan --stop without a daemon = %d, want 1", code)
	}
}

// TestScanIgnoresAnUnknownWord: a job that calls the command with one keeps its scans.
func TestScanIgnoresAnUnknownWord(t *testing.T) {
	before := socketPath
	t.Cleanup(func() { socketPath = before })
	socketPath = startTestDaemon(t, trigger.Result{OK: true})
	for _, args := range [][]string{{"sentinel"}, {"--stop", "sentinel"}} {
		out := stderrOf(t, func() {
			if code := scanCommand(args); code != 0 {
				t.Errorf("scan %q = %d, want 0", args, code)
			}
		})
		if !strings.Contains(out, "scan.argument.unknown") || !strings.Contains(out, "triggered scan complete") {
			t.Errorf("scan %q logged %q, want a warning and a scan", args, out)
		}
		if strings.Contains(out, "sentinel") {
			t.Errorf("the log shows the word, which can be a secret:\n%s", out)
		}
	}
}

// TestStopper_order holds every order in which the queue and the server can bring a
// stop, beside the scans before and after it.
func TestStopper_order(t *testing.T) {
	t.Parallel()
	t.Run("answered before the server says it took it", func(t *testing.T) {
		t.Parallel()
		var s stopper
		if ended, outlived := s.answer(1); ended || outlived {
			t.Errorf("answer = %v, %v with nothing running", ended, outlived)
		}
		ctx, end, ok := s.begin(t.Context())
		if !ok {
			t.Fatal("a scan asked for after the stop was refused")
		}
		s.accepted(1)
		if ctx.Err() != nil {
			t.Error("a stop ended a scan that was asked for after it")
		}
		if end(nil) {
			t.Error("a scan that went to its end counts as stopped")
		}
	})
	t.Run("two stops with a scan between them", func(t *testing.T) {
		t.Parallel()
		var s stopper
		ctx, end, _ := s.begin(t.Context())
		s.accepted(2) // the server tells of the later one first
		if !errors.Is(context.Cause(ctx), errStoppedByHand) || !end(nil) {
			t.Errorf("cause = %v, want errStoppedByHand", context.Cause(ctx))
		}
		if ended, _ := s.answer(1); !ended {
			t.Error("the first stop tells of nothing, and a scan was ended")
		}
		if _, _, ok := s.begin(t.Context()); ok {
			t.Error("the scan before the second stop started")
		}
		s.accepted(1)
		if ended, _ := s.answer(2); !ended {
			t.Error("the second stop tells of nothing, and a scan was refused")
		}
		_, end, ok := s.begin(t.Context())
		if !ok {
			t.Fatal("no scan starts after the stops")
		}
		end(nil)
		if len(s.calls) != 0 || s.waiting != 0 {
			t.Errorf("left over: %v, %d waiting", s.calls, s.waiting)
		}
	})
	t.Run("a scan that starts before the server tells of the stop behind it", func(t *testing.T) {
		t.Parallel()
		var s stopper
		ctx, end, _ := s.begin(t.Context())
		s.accepted(1)
		if ctx.Err() == nil {
			t.Error("the scan goes on, and the stop behind it waits for hours")
		}
		end(nil)
	})
	for name, tc := range map[string]struct {
		err               error
		stopped, outlived bool
	}{
		"ended":                     {stopped: true},
		"a process outlives it":     {err: scheduler.ErrGroupSurvived, stopped: true, outlived: true},
		"it had failed just before": {err: errors.New("scan timeout exceeded")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var s stopper
			_, end, _ := s.begin(t.Context())
			s.accepted(1)
			if got := end(tc.err); got != tc.stopped {
				t.Errorf("stopped = %v, want %v", got, tc.stopped)
			}
			if _, outlived := s.answer(1); outlived != tc.outlived {
				t.Errorf("outlived = %v, want %v", outlived, tc.outlived)
			}
			if _, outlived := s.answer(2); outlived {
				t.Error("the next stop tells of the same process again")
			}
		})
	}
	t.Run("a stop after the end", func(t *testing.T) {
		t.Parallel()
		var s stopper
		_, end, _ := s.begin(t.Context())
		if end(nil) {
			t.Error("stopped = true")
		}
		s.accepted(1)
		if ended, _ := s.answer(1); ended {
			t.Error("a stop claims a scan that was over")
		}
	})
}

// TestScanStopEmptiesAFullQueue is a stop that finds no room in the queue.
func TestScanStopEmptiesAFullQueue(t *testing.T) {
	out := stderrOf(t, func() {
		_, begun := startStoppable(t)
		ended := []<-chan trigger.Event{askScan(t)}
		waitUntil(t, "the first scan runs", func() bool { return begun.Load() == 1 })
		for range queueCapacity {
			ended = append(ended, askScan(t))
		}
		if code := stopClient(socketPath); code != 0 {
			t.Errorf("scan --stop = %d, want 0", code)
		}
		for _, e := range ended {
			if ev := <-e; ev.OK {
				t.Errorf("a stopped scan ended with %+v", ev)
			}
		}
		// The one behind may begin before the command asks again.
		if n := begun.Load(); n > 2 {
			t.Errorf("scans started = %d, want 2 at most", n)
		}
	})
	if strings.Contains(out, "level=ERROR") {
		t.Errorf("the stop was told as a fault:\n%s", out)
	}
}

func TestPhaseWatchShowsARunWhileItGoesOn(t *testing.T) {
	logs := captureLogs(t, slog.LevelInfo)
	synctest.Test(t, func(t *testing.T) {
		reg := measure.NewRegistry(metricsPrefix)
		m := newRunMetrics(reg, &deadlineConfig, scheduler.RunRecord{}, false, time.Now())
		shows := func(want float64) bool {
			rec := httptest.NewRecorder()
			reg.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
			line := `fclones_scheduler_phase_started_timestamp_seconds{phase="scan"} ` + strconv.FormatFloat(want, 'f', -1, 64)
			return strings.Contains(rec.Body.String(), line+"\n")
		}
		start := time.Now()
		end := m.watch.begin(slog.With("scan_id", "0123"), phaseScan)
		time.Sleep(25 * time.Minute)
		synctest.Wait()
		if !shows(unixSeconds(start)) {
			t.Error("the page does not say since when the scan runs")
		}
		end()
		if !shows(0) {
			t.Error("the page still shows a scan after its end")
		}
		time.Sleep(time.Hour)
	})
	out := logs.String()
	if n := strings.Count(out, "run.phase.running"); n != 2 {
		t.Errorf("lines in 25 minutes = %d, want 2:\n%s", n, out)
	}
	if !strings.Contains(out, "scan_id=0123 phase=scan duration_s=1200") {
		t.Errorf("log = %q, want the phase and how long it runs", out)
	}
}
