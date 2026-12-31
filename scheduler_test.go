package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/docker-fclones-scheduler/internal/capbuf"
	"github.com/cplieger/docker-fclones-scheduler/internal/parsing"
	"github.com/cplieger/go/scheduler/v3"
	"pgregory.net/rapid"
)

// --- Tests: buildScanArgs ---

func TestBuildScanArgs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		want    []string
		cfg     config
		wantLen int
		wantErr bool
	}{
		{
			name:    "basic config",
			cfg:     config{ScanPath: "/data", Args: "--min-size 1024"},
			want:    []string{"group", "/data", "--min-size", "1024", "--cache", "-f", "json"},
			wantLen: 7,
		},
		{
			name:    "invalid scan path quotes",
			cfg:     config{ScanPath: `"/unclosed`, Args: ""},
			wantErr: true,
		},
		{
			name:    "invalid args quotes",
			cfg:     config{ScanPath: "/data", Args: `--flag "unclosed`},
			wantErr: true,
		},
		{
			name:    "empty args",
			cfg:     config{ScanPath: "/data", Args: ""},
			wantLen: 5,
		},
		{
			name:    "extra args",
			cfg:     config{ScanPath: "/data", Args: "--min-size 1M --threads 4"},
			wantLen: 9,
		},
		{
			name:    "invalid scan path unterminated",
			cfg:     config{ScanPath: `"unterminated`},
			wantErr: true,
		},
		{
			name:    "invalid extra args unterminated",
			cfg:     config{ScanPath: "/data", Args: `"unterminated`},
			wantErr: true,
		},
		{
			name:    "multiple paths",
			cfg:     config{ScanPath: "/data /media /backup", Args: ""},
			want:    []string{"group", "/data", "/media", "/backup", "--cache", "-f", "json"},
			wantLen: 7,
		},
	}

	// wrapperOwnedSuffix is the wrapper-appended tail: shared cache flag
	// plus the JSON report contract.
	wrapperOwnedSuffix := []string{"--cache", "-f", "json"}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := buildScanArgs(&tt.cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got[0] != "group" {
				t.Errorf("first arg = %q, want \"group\"", got[0])
			}
			if len(got) < 4 || !slices.Equal(got[len(got)-3:], wrapperOwnedSuffix) {
				t.Errorf("args = %v, want them to end with %v", got, wrapperOwnedSuffix)
			}
			if tt.wantLen > 0 && len(got) != tt.wantLen {
				t.Errorf("len = %d, want %d: %v", len(got), tt.wantLen, got)
			}
			if tt.want != nil && !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// --- Tests: buildActionArgs ---

func TestBuildActionArgs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		want    []string
		cfg     config
		wantNil bool
		wantErr bool
	}{
		{
			name:    "group action returns nil",
			cfg:     config{Action: actionGroup},
			wantNil: true,
		},
		{
			name: "remove action no extra args",
			cfg:  config{Action: actionRemove},
			want: []string{"remove"},
		},
		{
			name: "link action with extra args",
			cfg:  config{Action: actionLink, ActionArgs: "--soft"},
			want: []string{"link", "--soft"},
		},
		{
			name: "dedupe action with multiple args",
			cfg:  config{Action: actionDedupe, ActionArgs: "--rf-over 1 --dry-run"},
			want: []string{"dedupe", "--rf-over", "1", "--dry-run"},
		},
		{
			name:    "invalid action args quotes",
			cfg:     config{Action: actionRemove, ActionArgs: `"unterminated`},
			wantErr: true,
		},
		{
			name: "action args with quoted path",
			cfg:  config{Action: actionRemove, ActionArgs: `--path "/my dir"`},
			want: []string{"remove", "--path", "/my dir"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildActionArgs(&tt.cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantNil {
				if got != nil {
					t.Errorf("expected nil, got %v", got)
				}
				return
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildActionArgsAllActions(t *testing.T) {
	t.Parallel()
	for _, action := range []action{actionRemove, actionLink, actionDedupe} {
		t.Run(string(action), func(t *testing.T) {
			cfg := &config{Action: action}
			got, err := buildActionArgs(cfg)
			if err != nil {
				t.Fatalf("buildActionArgs(%q): unexpected error: %v", action, err)
			}
			if len(got) != 1 {
				t.Fatalf("buildActionArgs(%q) = %v, want [%q]", action, got, action)
			}
			if got[0] != string(action) {
				t.Errorf("buildActionArgs(%q)[0] = %q, want %q", action, got[0], action)
			}
		})
	}
}

// --- Property-based tests ---

func TestProperty_BuildActionArgsNilForGroup(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		cfg := &config{Action: actionGroup}
		got, err := buildActionArgs(cfg)
		if err != nil {
			rt.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			rt.Fatalf("expected nil for action %q, got %v", cfg.Action, got)
		}
	})
}

func TestProperty_BuildActionArgsStartsWithAction(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		action := rapid.SampledFrom([]action{actionRemove, actionLink, actionDedupe}).Draw(rt, "action")
		numArgs := rapid.IntRange(0, 5).Draw(rt, "numArgs")
		argTokens := make([]string, numArgs)
		for i := range numArgs {
			argTokens[i] = rapid.StringMatching(`--[a-z\-]{1,15}`).Draw(rt, "arg")
		}
		actionArgs := strings.Join(argTokens, " ")

		cfg := &config{Action: action, ActionArgs: actionArgs}
		got, err := buildActionArgs(cfg)
		if err != nil {
			rt.Fatalf("unexpected error: %v", err)
		}
		if got == nil {
			rt.Fatalf("expected non-nil for action %q", action)
		}
		if got[0] != string(action) {
			rt.Fatalf("first arg = %q, want %q", got[0], action)
		}
		if len(got) != 1+numArgs {
			rt.Fatalf("got %d args, want %d", len(got), 1+numArgs)
		}
	})
}

func TestProperty_BuildScanArgsStructure(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		scanPath := rapid.StringMatching(`/[a-z]{1,10}(/[a-z]{1,10}){0,3}`).Draw(rt, "scanPath")
		numArgs := rapid.IntRange(0, 3).Draw(rt, "numArgs")
		argTokens := make([]string, numArgs*2)
		for i := 0; i < numArgs*2; i += 2 {
			argTokens[i] = rapid.StringMatching(`--[a-z\-]{1,10}`).Draw(rt, "flag")
			argTokens[i+1] = rapid.StringMatching(`[a-zA-Z0-9]{1,10}`).Draw(rt, "value")
		}
		argsStr := strings.Join(argTokens, " ")

		cfg := &config{ScanPath: scanPath, Args: argsStr}
		got, err := buildScanArgs(cfg)
		if err != nil {
			rt.Fatalf("buildScanArgs(%+v): unexpected error: %v", cfg, err)
		}

		if got[0] != "group" {
			rt.Fatalf("buildScanArgs: first arg = %q, want \"group\"", got[0])
		}
		if len(got) < 4 || !slices.Equal(got[len(got)-3:], []string{"--cache", "-f", "json"}) {
			rt.Fatalf("buildScanArgs: args = %v, want the wrapper-owned suffix [--cache -f json]", got)
		}
	})
}

func TestNewScanIDFormat(t *testing.T) {
	t.Parallel()
	id := newScanID()
	if len(id) != 8 {
		t.Fatalf("newScanID() = %q (len %d), want 8 hex chars", id, len(id))
	}
	for _, r := range id {
		if !strings.ContainsRune("0123456789abcdef", r) {
			t.Errorf("newScanID() = %q contains non-lowercase-hex rune %q", id, r)
		}
	}
}

func TestDefaultCommandRunnerCancelSendsSIGTERM(t *testing.T) {
	t.Parallel()
	// Cancelling the context must SIGTERM the child, not SIGKILL it, so
	// fclones gets DefaultGrace to flush its cache.
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skipf("sleep not available: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cmd := defaultCommandRunner(ctx, "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cancel()
	err := cmd.Wait()
	if got := classifyExecOutcome(err); got != outcomeShutdown {
		t.Errorf("classifyExecOutcome(%v) = %v, want %v", err, got, outcomeShutdown)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Wait() error = %v, want an *exec.ExitError from a signalled process", err)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		t.Fatalf("exit status type = %T, want syscall.WaitStatus", exitErr.Sys())
	}
	if !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Errorf("child terminated by signaled=%v signal=%v, want SIGTERM (graceful shutdown)",
			ws.Signaled(), ws.Signal())
	}
}

func TestMarkerAction(t *testing.T) {
	t.Parallel()
	tests := []struct {
		ctxErr      error
		runErr      error
		name        string
		wantSet     bool
		wantHealthy bool
	}{
		{nil, nil, "clean run sets healthy", true, true},
		{nil, context.DeadlineExceeded, "failed run sets unhealthy", true, false},
		{context.Canceled, nil, "interrupted clean run leaves marker untouched", false, false},
		{context.Canceled, context.DeadlineExceeded, "interrupted failed run leaves marker untouched", false, false},
		{context.Canceled, fmt.Errorf("scan exec failed: %w", fmt.Errorf("%w: %w", scheduler.ErrGroupSurvived, context.Canceled)), "interrupted run with a surviving group sets unhealthy", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			set, healthy := markerAction(tt.ctxErr, tt.runErr)
			if set != tt.wantSet {
				t.Errorf("markerAction set=%v, want %v", set, tt.wantSet)
			}
			if set && healthy != tt.wantHealthy {
				t.Errorf("markerAction healthy=%v, want %v", healthy, tt.wantHealthy)
			}
		})
	}
}

// --- Tests: logDuplicateGroups ---

// makeDupReport builds a parsing.Report with n retained groups of
// dupsPerGroup duplicates each; totals default to matching the retained
// content (override to model a retention-capped decode).
func makeDupReport(n, dupsPerGroup, pathLen int) *parsing.Report {
	groups := make([]parsing.DuplicateGroup, n)
	for i := range groups {
		dups := make([]string, dupsPerGroup)
		for j := range dups {
			dups[j] = strings.Repeat("d", pathLen)
		}
		groups[i] = parsing.DuplicateGroup{
			Keeper:     strings.Repeat("k", pathLen),
			SizePerDup: "1 KB",
			Duplicates: dups,
		}
	}
	return &parsing.Report{
		Groups:          groups,
		TotalGroups:     n,
		TotalDuplicates: n * dupsPerGroup,
	}
}

func TestLogDuplicateGroups(t *testing.T) {
	t.Parallel()

	const dupFileMsg = `msg="duplicate file"`

	t.Run("emits every pair when under all caps", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		logDuplicateGroups(log, makeDupReport(3, 2, 8))

		out := buf.String()
		if got := strings.Count(out, dupFileMsg); got != 6 {
			t.Errorf("emitted %d duplicate-file lines, want 6", got)
		}
		if strings.Contains(out, "truncated") {
			t.Error("unexpected truncation message for an under-cap input")
		}
	})

	t.Run("stops at the byte cap before the pair cap", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		logDuplicateGroups(log, makeDupReport(1, 100, 1024))

		out := buf.String()
		if emitted := strings.Count(out, dupFileMsg); emitted == 0 || emitted >= 100 {
			t.Errorf("emitted %d duplicate-file lines, want a byte-capped count in (0,100)", emitted)
		}
		if !strings.Contains(out, "duplicate detail truncated, byte cap reached") {
			t.Error("missing byte-cap truncation message")
		}
		if !strings.Contains(out, "duplicate pairs truncated") {
			t.Error("missing final pairs-truncated summary")
		}
	})

	t.Run("stops at the 500-pair cap", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		logDuplicateGroups(log, makeDupReport(1, 600, 2))

		out := buf.String()
		if got := strings.Count(out, dupFileMsg); got != 500 {
			t.Errorf("emitted %d duplicate-file lines, want 500 (pair cap)", got)
		}
		if strings.Contains(out, "byte cap reached") {
			t.Error("byte cap fired unexpectedly for tiny paths")
		}
		if !strings.Contains(out, "duplicate pairs truncated") {
			t.Error("missing final pairs-truncated summary")
		}
	})

	t.Run("reports document totals when the decoder capped retention", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		// Models a retention-capped decode: maxLoggedGroups retained groups
		// but a 150-group document.
		report := makeDupReport(maxLoggedGroups, 1, 2)
		report.TotalGroups = 150
		report.TotalDuplicates = 150
		logDuplicateGroups(log, report)

		out := buf.String()
		if got := strings.Count(out, dupFileMsg); got != maxLoggedGroups {
			t.Errorf("emitted %d duplicate-file lines, want %d (retained groups)", got, maxLoggedGroups)
		}
		if !strings.Contains(out, "duplicate pairs truncated") {
			t.Error("missing final pairs-truncated summary")
		}
		if !strings.Contains(out, "total_pairs=150") || !strings.Contains(out, "total_groups=150") {
			t.Errorf("truncation summary must carry the document totals, got %q", out)
		}
	})

	t.Run("logs the pair whose cumulative detail bytes equal the cap exactly", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		// A single pair whose lengths sum to exactly logDetailCapBytes: the
		// cap is exclusive, so a pair landing right on it is still emitted.
		keeper := strings.Repeat("k", 10)
		dup := strings.Repeat("d", logDetailCapBytes-10)
		report := parsing.Report{
			Groups:          []parsing.DuplicateGroup{{Keeper: keeper, SizePerDup: "1 KB", Duplicates: []string{dup}}},
			TotalGroups:     1,
			TotalDuplicates: 1,
		}
		logDuplicateGroups(log, &report)

		out := buf.String()
		if got := strings.Count(out, dupFileMsg); got != 1 {
			t.Errorf("emitted %d duplicate-file lines, want 1 (a pair whose detail bytes equal the cap is logged; the cap is exclusive)", got)
		}
		if strings.Contains(out, "byte cap reached") {
			t.Errorf("byte-cap truncation fired when detail bytes only equalled the cap; the cap must be exclusive, got %q", out)
		}
	})

	t.Run("numbers groups one-based in the duplicate-file lines", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		report := parsing.Report{
			Groups: []parsing.DuplicateGroup{
				{Keeper: "/a/keeper", SizePerDup: "1 KB", Duplicates: []string{"/a/dup"}},
				{Keeper: "/b/keeper", SizePerDup: "1 KB", Duplicates: []string{"/b/dup"}},
			},
			TotalGroups:     2,
			TotalDuplicates: 2,
		}
		logDuplicateGroups(log, &report)

		// Groups are displayed one-based (index i renders as group i+1).
		out := buf.String()
		if !strings.Contains(out, "group=1") {
			t.Errorf("first group not labelled group=1 (one-based display), got %q", out)
		}
		if !strings.Contains(out, "group=2") {
			t.Errorf("second group not labelled group=2 (one-based display), got %q", out)
		}
	})

	t.Run("sanitizes the keeper and duplicate paths", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, nil))

		report := parsing.Report{
			Groups: []parsing.DuplicateGroup{{
				Keeper:     "/data/k\x1b[2J\u009b.txt",
				SizePerDup: "1 KB",
				Duplicates: []string{"/data/d\u202egnp\u2028.txt"},
			}},
			TotalGroups:     1,
			TotalDuplicates: 1,
		}
		logDuplicateGroups(log, &report)

		recs := jsonRecords(t, buf.String())
		if len(recs) != 1 {
			t.Fatalf("logDuplicateGroups logged %d records, want 1: %q", len(recs), buf.String())
		}
		if got, want := recs[0]["keeper"], "/data/k [2J .txt"; got != want {
			t.Errorf("logged keeper = %q, want %q", got, want)
		}
		if got, want := recs[0]["duplicate"], "/data/d gnp .txt"; got != want {
			t.Errorf("logged duplicate = %q, want %q", got, want)
		}
	})
}

func TestShouldRunAction(t *testing.T) {
	t.Parallel()

	t.Run("skips and logs when no duplicates and action is not group", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		got := shouldRunAction(log, &config{Action: actionLink}, false)

		if got {
			t.Error("shouldRunAction(dups=false, action=link) = true, want false")
		}
		if !strings.Contains(buf.String(), `msg="action skipped"`) || !strings.Contains(buf.String(), "reason=no_duplicates") {
			t.Errorf("expected 'action skipped' log with reason=no_duplicates, got %q", buf.String())
		}
	})

	t.Run("skips silently for the group action regardless of duplicates", func(t *testing.T) {
		t.Parallel()
		for _, dups := range []bool{false, true} {
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))

			got := shouldRunAction(log, &config{Action: actionGroup}, dups)

			if got {
				t.Errorf("shouldRunAction(dups=%v, action=group) = true, want false (report-only has no action)", dups)
			}
			if buf.Len() != 0 {
				t.Errorf("group action must skip silently, got %q", buf.String())
			}
		}
	})

	t.Run("runs silently when duplicates were found", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		got := shouldRunAction(log, &config{Action: actionLink}, true)

		if !got {
			t.Error("shouldRunAction(dups=true, action=link) = false, want true")
		}
		if buf.Len() != 0 {
			t.Errorf("expected no log when duplicates found, got %q", buf.String())
		}
	})
}

func TestPhaseContext(t *testing.T) {
	t.Parallel()

	t.Run("positive timeout sets a deadline exactly timeout from now", func(t *testing.T) {
		t.Parallel()
		// A synctest bubble puts time.Now and the deadline on the same fake
		// clock, so it is asserted to the nanosecond.
		synctest.Test(t, func(t *testing.T) {
			const timeout = 30 * time.Second
			start := time.Now()
			ctx, cancel := phaseContext(t.Context(), timeout)
			defer cancel()

			deadline, ok := ctx.Deadline()
			if !ok {
				t.Fatalf("phaseContext(bg, %s): no deadline set, want a deadline", timeout)
			}
			if d := deadline.Sub(start); d != timeout {
				t.Errorf("phaseContext(bg, %s) deadline in %s, want exactly %s from start", timeout, d, timeout)
			}
		})
	})

	t.Run("zero timeout sets no deadline", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := phaseContext(t.Context(), 0)
		defer cancel()

		if deadline, ok := ctx.Deadline(); ok {
			t.Errorf("phaseContext(bg, 0) deadline = %v, want no deadline (0 = unbounded phase)", deadline)
		}
	})

	t.Run("negative timeout sets no deadline", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := phaseContext(t.Context(), -1*time.Hour)
		defer cancel()

		if deadline, ok := ctx.Deadline(); ok {
			t.Errorf("phaseContext(bg, -1h) deadline = %v, want no deadline (non-positive = unbounded)", deadline)
		}
	})

	t.Run("zero timeout still cancels when the parent is cancelled", func(t *testing.T) {
		t.Parallel()
		parent, cancelParent := context.WithCancel(t.Context())
		ctx, cancel := phaseContext(parent, 0)
		defer cancel()

		select {
		case <-ctx.Done():
			t.Fatal("phaseContext child Done before parent cancelled")
		default:
		}

		cancelParent()

		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Error("phaseContext(parent, 0) child not cancelled after parent cancel; SIGTERM would not stop an unbounded phase")
		}
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Errorf("ctx.Err() = %v, want context.Canceled", ctx.Err())
		}
	})
}

// --- Tests: sweepStaleReports ---

func TestSweepStaleReports(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Two files matching reportTempPattern (created as runFclonesJob creates
	// them) plus one non-matching file that must survive the sweep.
	var stale []string
	for range 2 {
		f, err := os.CreateTemp(dir, reportTempPattern)
		if err != nil {
			t.Fatalf("CreateTemp: %v", err)
		}
		_ = f.Close()
		stale = append(stale, f.Name())
	}
	keep := filepath.Join(dir, "keep.dat")
	if err := os.WriteFile(keep, []byte("state"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sweepStaleReports(dir)

	for _, p := range stale {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("stale report %q still present after sweep (err=%v), want removed", p, err)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("non-matching file %q removed by sweep (err=%v), want kept", keep, err)
	}
}

func TestSweepStaleReportsContinuesPastUnremovable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// The unremovable entry sorts BEFORE the removable one (filepath.Glob
	// sorts matches), so the loop must survive the os.Remove failure to
	// reach and delete the removable file (ENOTEMPTY on a non-empty dir).
	blocked := filepath.Join(dir, "fclones_report_aaa.txt")
	if err := os.Mkdir(blocked, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "child"), []byte("y"), 0o644); err != nil {
		t.Fatalf("WriteFile child: %v", err)
	}
	removable := filepath.Join(dir, "fclones_report_bbb.txt")
	if err := os.WriteFile(removable, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sweepStaleReports(dir)

	if _, err := os.Stat(removable); !os.IsNotExist(err) {
		t.Errorf("removable match still present after sweep (err=%v); the unremovable sibling aborted the loop", err)
	}
	if _, err := os.Stat(blocked); err != nil {
		t.Errorf("unremovable directory %q gone (err=%v), want it left in place", blocked, err)
	}
}

// A report temp file the sweep cannot delete is the only sign an operator
// gets that stale files are piling up; the failure must warn and name the
// file. A removed file stays at debug. Swaps the process-global logger, so
// this does not run in parallel.
func TestSweepStaleReportsWarnsOnlyAboutWhatItCouldNotRemove(t *testing.T) {
	dir := t.TempDir()

	// A non-empty directory whose name matches the glob makes os.Remove fail
	// with ENOTEMPTY; the plain file beside it is removed cleanly.
	blocked := filepath.Join(dir, "fclones_report_aaa.txt")
	if err := os.Mkdir(blocked, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "child"), []byte("y"), 0o644); err != nil {
		t.Fatalf("WriteFile child: %v", err)
	}
	removable := filepath.Join(dir, "fclones_report_bbb.txt")
	if err := os.WriteFile(removable, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	logs := captureLogs(t, slog.LevelWarn)

	sweepStaleReports(dir)

	out := logs.String()
	if !strings.Contains(out, `msg="failed to remove stale report temp file"`) {
		t.Errorf("sweepStaleReports(dir with an unremovable match) logged %q, want a removal-failure warning", out)
	}
	if !strings.Contains(out, blocked) {
		t.Errorf("sweepStaleReports warning = %q, want it to name the unremovable path %q", out, blocked)
	}
	if strings.Contains(out, removable) {
		t.Errorf("sweepStaleReports warning = %q, want no warning about %q, which it removed", out, removable)
	}
}

func TestClassifyAndLogOutcome(t *testing.T) {
	t.Parallel()

	cancelledCtx := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}

	t.Run("success returns not-done with no error and logs nothing", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		_, done, err := classifyAndLogOutcome(t.Context(), log,
			"scan", nil, time.Minute, time.Second,
			&capbuf.Buffer{Max: 1024}, nil)

		if done {
			t.Error("classifyAndLogOutcome(success) done = true, want false")
		}
		if err != nil {
			t.Errorf("classifyAndLogOutcome(success) err = %v, want nil", err)
		}
		if buf.Len() != 0 {
			t.Errorf("classifyAndLogOutcome(success) logged %q, want no output", buf.String())
		}
	})

	t.Run("shutdown returns done with nil error and logs interrupted", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))

		_, done, err := classifyAndLogOutcome(cancelledCtx(), log,
			"scan", context.Canceled, time.Minute, time.Second,
			&capbuf.Buffer{Max: 1024}, nil)

		if !done {
			t.Error("classifyAndLogOutcome(shutdown) done = false, want true")
		}
		if err != nil {
			t.Errorf("classifyAndLogOutcome(shutdown) err = %v, want nil (expected shutdown is not an error)", err)
		}
		if !strings.Contains(buf.String(), `msg="scan interrupted"`) {
			t.Errorf("classifyAndLogOutcome(shutdown) log = %q, want it to contain 'scan interrupted'", buf.String())
		}
		if !strings.Contains(buf.String(), "outcome=shutdown") {
			t.Errorf("classifyAndLogOutcome(shutdown) log = %q, want the outcome=shutdown attr", buf.String())
		}
	})

	t.Run("timeout returns done with a timeout error and logs stderr", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		stderr := &capbuf.Buffer{Max: 1024}
		_, _ = stderr.Write([]byte("boom"))

		_, done, err := classifyAndLogOutcome(t.Context(), log,
			"scan", context.DeadlineExceeded, 30*time.Second, 31*time.Second,
			stderr, nil)

		if !done {
			t.Error("classifyAndLogOutcome(timeout) done = false, want true")
		}
		if err == nil || !strings.Contains(err.Error(), "scan timeout exceeded after 30s") {
			t.Errorf("classifyAndLogOutcome(timeout) err = %v, want 'scan timeout exceeded after 30s'", err)
		}
		out := buf.String()
		if !strings.Contains(out, `msg="scan timeout exceeded"`) || !strings.Contains(out, "stderr=boom") {
			t.Errorf("classifyAndLogOutcome(timeout) log = %q, want the timeout message and captured stderr", out)
		}
		if !strings.Contains(out, "outcome=timeout") {
			t.Errorf("classifyAndLogOutcome(timeout) log = %q, want the outcome=timeout attr", out)
		}
	})

	t.Run("exec error returns done with an exec error and omits stdout when nil", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		stderr := &capbuf.Buffer{Max: 1024}
		_, _ = stderr.Write([]byte("permission denied"))

		_, done, err := classifyAndLogOutcome(t.Context(), log,
			"scan", errors.New("exit status 1"), time.Minute, 2*time.Second,
			stderr, nil)

		if !done {
			t.Error("classifyAndLogOutcome(exec_error) done = false, want true")
		}
		if err == nil || !strings.Contains(err.Error(), "scan exec failed") {
			t.Errorf("classifyAndLogOutcome(exec_error) err = %v, want 'scan exec failed'", err)
		}
		out := buf.String()
		if !strings.Contains(out, `msg="scan failed"`) || !strings.Contains(out, "stderr=\"permission denied\"") {
			t.Errorf("classifyAndLogOutcome(exec_error) log = %q, want failure message and stderr", out)
		}
		if !strings.Contains(out, "outcome=exec_error") {
			t.Errorf("classifyAndLogOutcome(exec_error) log = %q, want the outcome=exec_error attr", out)
		}
		if strings.Contains(out, "stdout=") {
			t.Errorf("classifyAndLogOutcome(exec_error, stdout=nil) log = %q, must not emit a stdout attr", out)
		}
	})

	t.Run("exec error logs stdout and extra attrs for the action phase", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		stderr := &capbuf.Buffer{Max: 1024}
		stdout := &capbuf.Buffer{Max: 1024}
		_, _ = stdout.Write([]byte("actionout"))

		_, done, err := classifyAndLogOutcome(t.Context(), log,
			"action", errors.New("exit status 1"), time.Minute, time.Second,
			stderr, stdout, "action", "link")

		if !done || err == nil {
			t.Fatalf("classifyAndLogOutcome(action exec_error) = (%v, %v), want (true, error)", done, err)
		}
		out := buf.String()
		if !strings.Contains(out, "stdout=actionout") {
			t.Errorf("classifyAndLogOutcome(action, stdout set) log = %q, want a stdout attr", out)
		}
		if !strings.Contains(out, "action=link") {
			t.Errorf("classifyAndLogOutcome(action) log = %q, want the extra action=link attr", out)
		}
	})
}

// --- Tests: runFclonesAction summary verdict ---

// summaryRunner returns a CommandRunner whose child prints line on stderr and
// exits 0, standing in for an fclones action phase that reports the given
// summary. fclones prints its summary on stderr, which is where
// resolveActionSummary looks first.
func summaryRunner(line string) scheduler.CommandRunner {
	return func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return scheduler.NewCommandRunner(scheduler.DefaultGrace)(ctx, "sh", "-c", `printf '%s\n' "$1" >&2`, "summaryRunner", line)
	}
}

// TestRunFclonesActionZeroDedupedFailsTheRun pins the verdict on a mutating
// action that exits 0: a recognized summary reporting zero processed files is
// a failed run (fclones logs exactly that when it cannot open a duplicate for
// write), while an unrecognized one stays a drift warning -- which is what a
// `--dry-run` action produces, since fclones then reports "Would process".
func TestRunFclonesActionZeroDedupedFailsTheRun(t *testing.T) {
	tests := []struct {
		name     string
		act      action
		summary  string
		wantLine string
		wantErr  bool
	}{
		{
			name:     "recognized zero summary fails the run",
			act:      actionLink,
			summary:  "[2026-01-01 00:00:00.000] fclones:  info: Processed 0 files and reclaimed 0 B space",
			wantLine: `msg="action reclaimed nothing; failing the run"`,
			wantErr:  true,
		},
		{
			name:     "an estimated zero fails the run too",
			act:      actionDedupe,
			summary:  "[2026-01-01 00:00:00.000] fclones:  info: Processed 0 files and reclaimed up to 0 B space",
			wantLine: `msg="action reclaimed nothing; failing the run"`,
			wantErr:  true,
		},
		{
			name:     "recognized non-zero summary completes",
			act:      actionLink,
			summary:  "[2026-01-01 00:00:00.000] fclones:  info: Processed 1 files and reclaimed 38 B space",
			wantLine: `msg="action complete"`,
		},
		{
			name:     "dry-run wording stays a drift warning",
			act:      actionLink,
			summary:  "[2026-01-01 00:00:00.000] fclones:  info: Would process 1 files and reclaim 38 B space",
			wantLine: `msg="action summary not recognized, possible fclones format drift"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			report := filepath.Join(t.TempDir(), "report.txt")
			if err := os.WriteFile(report, []byte("{}\n"), 0o600); err != nil {
				t.Fatalf("Setup: write report: %v", err)
			}
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			cfg := &config{Action: test.act, PhaseTimeout: time.Minute}

			_, err := runFclonesAction(t.Context(), cfg, report, &parsing.Report{}, log, summaryRunner(test.summary), newPhaseWatch())

			if (err != nil) != test.wantErr {
				t.Fatalf("runFclonesAction(%q) error = %v, want error: %v", test.summary, err, test.wantErr)
			}
			out := buf.String()
			if !strings.Contains(out, test.wantLine) {
				t.Errorf("runFclonesAction(%q) log = %q, want it to contain %s", test.summary, out, test.wantLine)
			}
			if test.wantErr && !strings.Contains(out, "outcome=action_no_op") {
				t.Errorf("runFclonesAction(%q) log = %q, want the outcome=action_no_op attr", test.summary, out)
			}
			if !test.wantErr && strings.Contains(out, "action reclaimed nothing") {
				t.Errorf("runFclonesAction(%q) log = %q, want no no-op verdict", test.summary, out)
			}
		})
	}
}

// jsonRecords decodes every JSON log record in out, failing on a line that is
// not one.
func jsonRecords(t *testing.T, out string) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log record %q: %v", line, err)
		}
		recs = append(recs, rec)
	}
	return recs
}

// TestClassifyAndLogOutcomeSanitizesCapturedOutput pins the captured stderr and
// stdout tails a failed phase logs: each control, C1, bidi or line-separator
// rune an attacker-named path carries is a space in the record, and a newline
// stays for the handler to escape.
func TestClassifyAndLogOutcomeSanitizesCapturedOutput(t *testing.T) {
	t.Parallel()
	const (
		raw  = "cannot read file /data/a\x1b[2J\u009b\u202egnp.txt\u2028x\n"
		want = "cannot read file /data/a [2J  gnp.txt x\n"
	)
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	stderr := &capbuf.Buffer{Max: 1024}
	stdout := &capbuf.Buffer{Max: 1024}
	_, _ = stderr.Write([]byte(raw))
	_, _ = stdout.Write([]byte(raw))

	_, _, _ = classifyAndLogOutcome(t.Context(), log,
		"action", errors.New("exit status 1"), time.Minute, time.Second,
		stderr, stdout)

	recs := jsonRecords(t, buf.String())
	if len(recs) != 1 {
		t.Fatalf("classifyAndLogOutcome logged %d records, want 1: %q", len(recs), buf.String())
	}
	for _, key := range []string{"stderr", "stdout"} {
		if got := recs[0][key]; got != want {
			t.Errorf("logged %s = %q, want %q", key, got, want)
		}
	}
}

// TestRunFclonesActionSanitizesTheSummaryLine pins the action summary line on
// every record and error that carries it: the log keeps a carriage return for
// the handler to escape, while the error text, a single line, turns it into a
// space with the other unsafe runes.
func TestRunFclonesActionSanitizesTheSummaryLine(t *testing.T) {
	tests := []struct {
		name       string
		summary    string
		wantResult string
		wantErr    string
		records    int
	}{
		{
			name:       "a zero summary fails the run",
			summary:    "fclones:  info: Processed 0 files and reclaimed 0 B space\r\x1b[2J\u202e",
			wantResult: "Processed 0 files and reclaimed 0 B space\r [2J ",
			wantErr:    "link action reclaimed nothing over the duplicates the scan found: Processed 0 files and reclaimed 0 B space  [2J ",
			records:    1,
		},
		{
			name:       "an unrecognized last line warns and completes",
			summary:    "fclones:  warn: cannot read file /data/a\x1b[2J\u009b\u202egnp.txt\u2028x",
			wantResult: "fclones:  warn: cannot read file /data/a [2J  gnp.txt x",
			records:    2,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			report := filepath.Join(t.TempDir(), "report.txt")
			if err := os.WriteFile(report, []byte("{}\n"), 0o600); err != nil {
				t.Fatalf("Setup: write report: %v", err)
			}
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, nil))
			cfg := &config{Action: actionLink, PhaseTimeout: time.Minute}

			_, err := runFclonesAction(t.Context(), cfg, report, &parsing.Report{}, log, summaryRunner(test.summary), newPhaseWatch())

			gotErr := ""
			if err != nil {
				gotErr = err.Error()
			}
			if gotErr != test.wantErr {
				t.Errorf("runFclonesAction error = %q, want %q", gotErr, test.wantErr)
			}
			results := 0
			for _, rec := range jsonRecords(t, buf.String()) {
				got, ok := rec["result"]
				if !ok {
					continue
				}
				results++
				if got != test.wantResult {
					t.Errorf("record %q logged result = %q, want %q", rec["msg"], got, test.wantResult)
				}
			}
			if results != test.records {
				t.Errorf("runFclonesAction logged %d records with a result attr, want %d: %q", results, test.records, buf.String())
			}
		})
	}
}

// A file that moves between the scan and the action leaves its group untouched, as
// fclones reports it. Only when that explains every group is the run a good one.
func TestRunFclonesActionNothingLeftToDo(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	whole := parsing.DuplicateGroup{Keeper: file("a"), Duplicates: []string{file("b"), file("c")}}
	lostKeeper := parsing.DuplicateGroup{Keeper: filepath.Join(dir, "gone"), Duplicates: []string{file("d")}}
	lostCopy := parsing.DuplicateGroup{Keeper: file("e"), Duplicates: []string{file("f"), filepath.Join(dir, "moved")}}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("nowhere", link); err != nil {
		t.Fatal(err)
	}
	lostTarget := parsing.DuplicateGroup{Keeper: file("h"), Duplicates: []string{link}}
	escaped := parsing.DuplicateGroup{Keeper: file("i"), Duplicates: []string{filepath.Join(dir, `Caf\xE9`)}}
	unreadable := parsing.DuplicateGroup{Keeper: file("g"), Duplicates: []string{filepath.Join(dir, "a", "below-a-file")}}
	const nothing = "[2026-01-01 00:00:00.000] fclones:  info: Processed 0 files and reclaimed 0 B space"
	for name, tc := range map[string]struct {
		groups  []parsing.DuplicateGroup
		total   int
		wantErr bool
	}{
		"the keeper is gone":                {[]parsing.DuplicateGroup{lostKeeper}, 1, false},
		"a file is gone in each group":      {[]parsing.DuplicateGroup{lostKeeper, lostCopy}, 2, false},
		"a link leads nowhere":              {[]parsing.DuplicateGroup{lostTarget}, 1, false},
		"a name that fclones escaped":       {[]parsing.DuplicateGroup{escaped}, 1, true},
		"one group is whole":                {[]parsing.DuplicateGroup{lostKeeper, whole}, 2, true},
		"a file that cannot be looked at":   {[]parsing.DuplicateGroup{unreadable}, 1, true},
		"more groups than the log retained": {[]parsing.DuplicateGroup{lostKeeper}, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			act, err := runFclonesAction(t.Context(), &config{Action: actionLink, PhaseTimeout: time.Minute}, file("report"),
				&parsing.Report{Groups: tc.groups, TotalGroups: tc.total}, slog.New(slog.NewTextHandler(&buf, nil)), summaryRunner(nothing), newPhaseWatch())
			if (err != nil) != tc.wantErr {
				t.Errorf("error = %v, want one: %t", err, tc.wantErr)
			}
			want := resultSuccess
			if tc.wantErr {
				want = resultActionNoOp
			}
			if act.result != want {
				t.Errorf("result = %q, want %q", act.result, want)
			}
			if told := strings.Contains(buf.String(), "files moved since the scan, nothing left to do"); told == tc.wantErr {
				t.Errorf("the line on moved files is there: %t, want %t", told, !tc.wantErr)
			}
		})
	}
}
