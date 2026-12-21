package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/slogx/capture"
)

// TestDispatch_unknownSubcommandOmitsOperand pins the refusal of an unknown
// container subcommand: exit 2 (usage error), the slot named by position,
// every accepted command listed, and the operand itself absent, since a
// secret expansion can land in the command slot (rule 10.2).
func TestDispatch_unknownSubcommandOmitsOperand(t *testing.T) {
	capture.SwapDefault(t, slog.Default())
	const canary = "canary-c7f3-secret"
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })
	os.Args = []string{"fclones-wrapper", canary}
	t.Setenv("LOG_LEVEL", "info")

	var code int
	out := stderrOf(t, func() { code = dispatch() })

	if code != 2 {
		t.Errorf("dispatch() with an unknown subcommand = %d, want 2", code)
	}
	if strings.Contains(out, canary) {
		t.Errorf("stderr carries the rejected subcommand: %q", out)
	}
	var line string
	for l := range strings.Lines(out) {
		if strings.Contains(l, `msg="unknown subcommand"`) {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("stderr = %q, want an unknown subcommand record", out)
	}
	for _, want := range []string{"level=ERROR", "position=1", `valid="daemon, scan, health"`, "outcome=bad_subcommand"} {
		if !strings.Contains(line, want) {
			t.Errorf("unknown subcommand record = %q, want %s", line, want)
		}
	}
}

// TestDispatch_stopDuringTheCacheCheckFollowsTheModesStopRule pins that the
// daemon catches its stop signal before the cache check, and that a check the
// stop ended is a shutdown by the mode's stop rule, never a cache fault. The
// test's own SIGTERM subscription keeps a signal the daemon misses from
// killing the test binary: the check then fails on its timeout instead.
func TestDispatch_stopDuringTheCacheCheckFollowsTheModesStopRule(t *testing.T) {
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(guard) })

	for _, tt := range []struct {
		name, interval, level, msg string
		code                       int
	}{
		{"built-in schedule", "3h", "INFO", "stopped during the start-up checks", 0},
		{"outside scheduler", "off", "INFO", "stopped during the start-up checks", 0},
		{"one scan", "0", "WARN", "run-once stopped before its scan; batch run failed", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			capture.SwapDefault(t, slog.Default())
			setCleanFclonesEnv(t)
			t.Setenv("SCAN_INTERVAL", tt.interval)
			t.Setenv("LOG_LEVEL", "info")
			origArgs, origMarker, origProbe := os.Args, healthMarkerPath, cacheProbe
			t.Cleanup(func() { os.Args, healthMarkerPath, cacheProbe = origArgs, origMarker, origProbe })
			os.Args = []string{"fclones-wrapper"}
			healthMarkerPath = filepath.Join(t.TempDir(), "healthy")
			sent := make(chan error, 1)
			cacheProbe = func(ctx context.Context, _ string) (*filesafe.Reach, error) {
				err := syscall.Kill(os.Getpid(), syscall.SIGTERM)
				sent <- err
				if err != nil {
					return nil, err
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}

			var code int
			out := stderrOf(t, func() { code = dispatch() })
			select {
			case err := <-sent:
				if err != nil {
					t.Fatalf("signal the test process: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("the cache probe never ran; stderr:\n%s", out)
			}

			if code != tt.code {
				t.Errorf("dispatch() stopped during the cache check = %d, want %d; stderr:\n%s", code, tt.code, out)
			}
			for _, bad := range []string{"cache directory verification failed", "timed out"} {
				if strings.Contains(out, bad) {
					t.Errorf("stderr carries %q, want a shutdown and no cache fault:\n%s", bad, out)
				}
			}
			var line string
			for l := range strings.Lines(out) {
				if strings.Contains(l, `msg="`+tt.msg+`"`) {
					line = l
				}
			}
			if line == "" {
				t.Fatalf("stderr = %q, want a %q record", out, tt.msg)
			}
			for _, want := range []string{"level=" + tt.level, "outcome=shutdown"} {
				if !strings.Contains(line, want) {
					t.Errorf("stop record = %q, want %s", line, want)
				}
			}
		})
	}
}

// TestServe_aStopBeforeTheFirstRunFollowsTheModesStopRule enters serve with
// the context already ended, as a stop during the stale-report sweep leaves it.
func TestServe_aStopBeforeTheFirstRunFollowsTheModesStopRule(t *testing.T) {
	modes := []struct {
		name  string
		mode  runMode
		level slog.Level
		msg   string
		want  error
	}{
		{"built-in schedule", modeBuiltin, slog.LevelInfo, "stopped during the start-up checks", nil},
		{"outside scheduler", modeExternal, slog.LevelInfo, "stopped during the start-up checks", nil},
		{"one scan", modeOnce, slog.LevelWarn, "run-once stopped before its scan; batch run failed", errStartStopped},
	}
	listeners := []struct {
		name string
		addr func(*testing.T) string
	}{
		{"no ops listener", func(*testing.T) string { return "" }},
		{"ops listener", freeAddr},
	}
	for _, m := range modes {
		for _, l := range listeners {
			t.Run(m.name+", "+l.name, func(t *testing.T) {
				useTempPaths(t)
				rec := capture.Default(t)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				cfg := &config{Mode: m.mode, Interval: time.Hour, Action: actionGroup, MetricsListenAddr: l.addr(t)}

				if err := serve(ctx, cfg, health.NewStatus(), &readiness{}); !errors.Is(err, m.want) {
					t.Errorf("serve after a stop = %v, want %v", err, m.want)
				}
				if n := rec.CountLevel(m.level, m.msg); n != 1 {
					t.Errorf("%s %q records = %d, want 1; records: %q", m.level, m.msg, n, rec.Messages())
				}
				if !rec.HasAttr(capture.Message(m.msg), logKeyOutcome, "shutdown") {
					t.Errorf("%q record lacks %s=shutdown", m.msg, logKeyOutcome)
				}
				if rec.Contains("container started") || rec.CountLevel(slog.LevelError, "") != 0 {
					t.Errorf("records = %q, want no run started and no error", rec.Messages())
				}
			})
		}
	}
}

// TestServe_aStopDuringTheBindIsAShutdown stops serve while it waits out an
// occupied port in httpserver's bind retry: serve must end when the stop
// lands, not when the retry window closes, and as a shutdown, so only a stop
// check after the bind passes it.
func TestServe_aStopDuringTheBindIsAShutdown(t *testing.T) {
	useTempPaths(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	synctest.Test(t, func(t *testing.T) {
		rec := capture.Default(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cfg := &config{Mode: modeBuiltin, Interval: time.Hour, Action: actionGroup, MetricsListenAddr: taken.Addr().String()}
		done := make(chan error, 1)
		go func() { done <- serve(ctx, cfg, health.NewStatus(), &readiness{}) }()

		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("serve returned %v before the stop, want it waiting out the occupied port", err)
		default:
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve stopped during the bind = %v, want nil", err)
			}
		default:
			t.Error("serve did not end when the stop landed during the bind")
			<-done // the retry window runs out on the fake clock, so the goroutine ends
		}
		const msg = "stopped during the start-up checks"
		if n := rec.CountLevel(slog.LevelInfo, msg); n != 1 {
			t.Errorf("INFO %q records = %d, want 1; records: %q", msg, n, rec.Messages())
		}
		if rec.CountLevel(slog.LevelError, "") != 0 {
			t.Errorf("records = %q, want no error", rec.Messages())
		}
	})
}
