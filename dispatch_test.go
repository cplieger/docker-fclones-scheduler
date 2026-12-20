package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/filesafe"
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
// daemon catches its stop signal before the start-up checks. A SIGTERM while
// the cache check runs ends the start as a shutdown: the built-in schedule
// exits 0 with an INFO line, the one-scan mode exits 1 with a WARN, and
// neither reports a cache fault. The test holds its own SIGTERM
// subscription, so a signal the daemon does not catch leaves the check to
// its 10-second limit and fails the test on the timeout text instead of
// killing the test binary.
func TestDispatch_stopDuringTheCacheCheckFollowsTheModesStopRule(t *testing.T) {
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(guard) })

	for _, tt := range []struct {
		name, interval, level, msg string
		code                       int
	}{
		{"built-in schedule", "3h", "INFO", "stopped during the start-up checks", 0},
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
			cacheProbe = func(ctx context.Context, _ string) (*filesafe.Reach, error) {
				if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
					return nil, err
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}

			var code int
			out := stderrOf(t, func() { code = dispatch() })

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
