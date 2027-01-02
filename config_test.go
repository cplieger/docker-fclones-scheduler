package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx/capture"
	"pgregory.net/rapid"
)

// setCleanFclonesEnv neutralises every FCLONES_* env var that loadConfig
// reads. Without this, an inherited env from a developer's shell or CI
// runner can crash an in-process loadConfig test.
func setCleanFclonesEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SCAN_INTERVAL", "3h")
	t.Setenv("FCLONES_SCAN_PATHS", scanDir)
	t.Setenv("FCLONES_ARGS", "")
	t.Setenv("FCLONES_ACTION", string(actionGroup))
	t.Setenv("FCLONES_ACTION_ARGS", "")
	t.Setenv("ALLOW_UNSAFE_ARGS", "")
	t.Setenv("SCAN_TIMEOUT", "12h")
}

func TestLoadConfig(t *testing.T) {
	setCleanFclonesEnv(t)
	t.Setenv("SCAN_INTERVAL", "1h")
	t.Setenv("FCLONES_SCAN_PATHS", "/data")
	t.Setenv("FCLONES_ARGS", "--min 1024")
	t.Setenv("FCLONES_ACTION", "dedupe")
	t.Setenv("FCLONES_ACTION_ARGS", "--rf-over 1")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Interval != time.Hour {
		t.Errorf("Interval = %s, want 1h", cfg.Interval)
	}
	if cfg.Mode != modeBuiltin {
		t.Errorf("Mode = %s, want built-in for a duration interval", cfg.Mode)
	}
	if cfg.ScanPath != "/data" {
		t.Errorf("ScanPath = %q, want %q", cfg.ScanPath, "/data")
	}
	if cfg.Args != "--min 1024" {
		t.Errorf("Args = %q, want %q", cfg.Args, "--min 1024")
	}
	if cfg.Action != actionDedupe {
		t.Errorf("Action = %q, want %q", cfg.Action, actionDedupe)
	}
	if cfg.ActionArgs != "--rf-over 1" {
		t.Errorf("ActionArgs = %q, want %q", cfg.ActionArgs, "--rf-over 1")
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	setCleanFclonesEnv(t)
	t.Setenv("SCAN_INTERVAL", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Interval != defaultInterval {
		t.Errorf("Interval = %s, want default %s", cfg.Interval, defaultInterval)
	}
	if cfg.Mode != modeBuiltin {
		t.Errorf("Mode = %s, want built-in when interval is unset (default cadence)", cfg.Mode)
	}
	if cfg.ScanPath != scanDir {
		t.Errorf("ScanPath = %q, want %q", cfg.ScanPath, scanDir)
	}
	if cfg.Action != actionGroup {
		t.Errorf("Action = %q, want %q", cfg.Action, actionGroup)
	}
	if cfg.Args != "" {
		t.Errorf("Args = %q, want empty", cfg.Args)
	}
}

func TestLoadConfigScheduleDisabled(t *testing.T) {
	for _, value := range []string{"off", "OFF", "disabled", "Disabled"} {
		t.Run(value, func(t *testing.T) {
			setCleanFclonesEnv(t)
			t.Setenv("SCAN_INTERVAL", value)

			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.Mode != modeExternal {
				t.Errorf("SCAN_INTERVAL=%q: Mode = %s, want external", value, cfg.Mode)
			}
		})
	}
}

func TestLoadConfigRunOnce(t *testing.T) {
	// Distinct from off/disabled idle mode: a zero duration runs one scan
	// then exits.
	for _, value := range []string{"0", "0s", "0h"} {
		t.Run(value, func(t *testing.T) {
			setCleanFclonesEnv(t)
			t.Setenv("SCAN_INTERVAL", value)

			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.Mode != modeOnce {
				t.Errorf("SCAN_INTERVAL=%q: Mode = %s, want once", value, cfg.Mode)
			}
		})
	}
}

func TestLoadConfigNegativeIntervalFallsBackToDefault(t *testing.T) {
	// A negative duration is a likely typo; must not disable scanning.
	for _, value := range []string{"-1h", "-30m", "-1s"} {
		t.Run(value, func(t *testing.T) {
			setCleanFclonesEnv(t)
			t.Setenv("SCAN_INTERVAL", value)

			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig with SCAN_INTERVAL=%q: unexpected error: %v", value, err)
			}
			if cfg.Mode != modeBuiltin {
				t.Errorf("SCAN_INTERVAL=%q: Mode = %s, want built-in", value, cfg.Mode)
			}
			if cfg.Interval != defaultInterval {
				t.Errorf("SCAN_INTERVAL=%q: Interval = %s, want default %s", value, cfg.Interval, defaultInterval)
			}
		})
	}
}

func TestLoadConfigGarbageIntervalFallsBackToDefault(t *testing.T) {
	setCleanFclonesEnv(t)
	t.Setenv("SCAN_INTERVAL", "not-a-duration")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Mode != modeBuiltin {
		t.Errorf("Mode = %s, want built-in on unparseable non-sentinel value", cfg.Mode)
	}
	if cfg.Interval != defaultInterval {
		t.Errorf("Interval = %s, want default %s", cfg.Interval, defaultInterval)
	}
}

func TestLoadConfigAllowUnsafe(t *testing.T) {
	setCleanFclonesEnv(t)
	t.Setenv("FCLONES_ARGS", "--transform /usr/bin/strip")
	t.Setenv("ALLOW_UNSAFE_ARGS", "true")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Args != "--transform /usr/bin/strip" {
		t.Errorf("Args = %q, want --transform flag to be accepted with ALLOW_UNSAFE", cfg.Args)
	}
}

func TestLoadConfigAllowUnsafeCaseInsensitive(t *testing.T) {
	setCleanFclonesEnv(t)
	// --transform's command is quoted so it stays ONE token; unquoted, clap
	// would read the trailing words as separate input paths.
	t.Setenv("FCLONES_ARGS", "--transform 'exiv2 -d a $IN'")
	t.Setenv("ALLOW_UNSAFE_ARGS", "TRUE")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.Args != "--transform 'exiv2 -d a $IN'" {
		t.Errorf("Args = %q, want the --transform flag accepted with ALLOW_UNSAFE=TRUE", cfg.Args)
	}
}

// TestRejectDangerousArgs pins the denylist and its matching rule. Every
// flag named here exists in the pinned fclones (--help-checked).
func TestRejectDangerousArgs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		input     string
		dangerous bool
	}{
		{"safe flags", "--min-size 1024 --threads 4", false},
		{"empty string", "", false},
		{"--transform bare", "--transform /usr/bin/evil", true},
		{"--transform=value", "--transform=/usr/bin/evil", true},
		{"--transform upper case", "--TRANSFORM=evil", true},
		{"--in-place mixed case", "--In-Place", true},
		{"buried in middle", "--min-size 1024 --transform evil --threads 4", true},
		{"longer flag sharing a prefix is safe", "--transformer 5", false},
		{"longer hyphenated flag sharing a prefix is safe", "--in-place-mode 5", false},
		{"no dashes is safe", "transform evil", false},
		{"--in-place bare", "--in-place", true},
		{"--in-place=value", "--IN-PLACE=true", true},
		{"--no-copy bare", "--no-copy", true},
		{"--no-copy=value", "--NO-COPY=true", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := rejectDangerousArgs(tt.input, "TEST_ENV")
			if (err != nil) != tt.dangerous {
				t.Errorf("rejectDangerousArgs(%q) error = %v, want dangerous=%v", tt.input, err, tt.dangerous)
			}
			if tt.dangerous && err != nil && !strings.Contains(err.Error(), "dangerous flag") {
				t.Errorf("rejectDangerousArgs(%q) error = %q, want it to mention 'dangerous flag'", tt.input, err)
			}
		})
	}
}

// --- Tests: verifyDir ---

func TestVerifyDirHappyPath(t *testing.T) {
	t.Parallel()
	if err := verifyDir(t.Context(), t.TempDir(), 5*time.Second); err != nil {
		t.Errorf("verifyDir on writable temp dir: unexpected error: %v", err)
	}
}

// TestVerifyDirRefusesAMissingFolder pins that /cache is a volume the
// operator provides: a missing folder is refused and never created.
func TestVerifyDirRefusesAMissingFolder(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "cache")
	if err := verifyDir(t.Context(), dir, 5*time.Second); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("verifyDir on a missing folder: error = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("verifyDir created the missing folder: Lstat error = %v, want fs.ErrNotExist", err)
	}
}

// TestVerifyDirRefusesASymlink pins that a /cache whose target can be
// redirected is refused before anything is written through it.
func TestVerifyDirRefusesASymlink(t *testing.T) {
	t.Parallel()
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "cache")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("setup: os.Symlink: %v", err)
	}
	// A file made and removed in target moves its modification time off
	// this past value, so a probe that ran through the link fails the test.
	past := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(target, past, past); err != nil {
		t.Fatalf("setup: os.Chtimes: %v", err)
	}
	if err := verifyDir(t.Context(), link, 5*time.Second); !errors.Is(err, filesafe.ErrSymlinkTarget) {
		t.Errorf("verifyDir on a symlink: error = %v, want filesafe.ErrSymlinkTarget", err)
	}
	if fi, err := os.Stat(target); err != nil || !fi.ModTime().Equal(past) {
		t.Errorf("symlink target after verifyDir: stat %v, error %v; want it untouched since %v", fi, err, past)
	}
}

// TestVerifyDirRefusesAFolderAnotherUserOwns pins the owner check. Only root
// can give a folder to another user, so the test needs root.
func TestVerifyDirRefusesAFolderAnotherUserOwns(t *testing.T) {
	t.Parallel()
	if os.Getuid() != 0 {
		t.Skip("needs root to give the folder to another user")
	}
	dir := t.TempDir()
	if err := os.Chown(dir, 12345, 12345); errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EINVAL) {
		t.Skipf("this root cannot give the folder to uid 12345: %v", err)
	} else if err != nil {
		t.Fatalf("setup: os.Chown: %v", err)
	}
	if err := verifyDir(t.Context(), dir, 5*time.Second); !errors.Is(err, filesafe.ErrNotOwned) {
		t.Errorf("verifyDir on another user's folder: error = %v, want filesafe.ErrNotOwned", err)
	}
}

// reachWarning is the one record warnCacheReach logs for reach, as the text
// handler writes it after its time field.
func reachWarning(reach string) string {
	return "level=WARN msg=cache.folder.reach_wide reach=" + strconv.Quote(reach) + "\n"
}

// recordsAfterTime drops each text record's time field, so a test compares
// whole records.
func recordsAfterTime(t *testing.T, logs string) []string {
	t.Helper()
	var out []string
	for line := range strings.Lines(logs) {
		_, rest, ok := strings.Cut(line, " ")
		if !ok || !strings.HasPrefix(line, "time=") {
			t.Fatalf("log record %q has no time field", line)
		}
		out = append(out, rest)
	}
	return out
}

// TestVerifyDirWarnsAsFilesafeReportsTheFolder pins the start warning on real
// folders: exactly one record carrying the reach filesafe reports, none when
// filesafe reports the owner alone, and never a path. The expectation comes
// from filesafe because an access-control list the test filesystem passes on
// can make even a 0700 folder reachable. The test needs a filesystem where a
// 0770 folder is reachable by others. Not parallel: it reads the default
// logger.
func TestVerifyDirWarnsAsFilesafeReportsTheFolder(t *testing.T) {
	for _, mode := range []os.FileMode{0o700, 0o770} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatalf("setup: os.Chmod: %v", err)
			}
			reach, err := filesafe.CheckDataDir(dir)
			if err != nil {
				t.Fatalf("setup: filesafe.CheckDataDir: %v", err)
			}
			var want []string
			switch {
			case reach != nil:
				want = []string{reachWarning(reach.String())}
			case mode&0o077 != 0:
				t.Fatalf("setup: filesafe.CheckDataDir on a %v folder reported the owner alone", mode)
			}
			logs := captureLogs(t, slog.LevelWarn)
			if err := verifyDir(t.Context(), dir, 5*time.Second); err != nil {
				t.Fatalf("verifyDir: %v", err)
			}
			if got := recordsAfterTime(t, logs.String()); !slices.Equal(got, want) {
				t.Errorf("records = %q, want %q", got, want)
			}
		})
	}
}

// TestWarnCacheReachLogsEveryReach pins warnCacheReach for each kind of
// reach, the unproven ones included, whatever the test filesystem proves.
// Not parallel: it reads the default logger.
func TestWarnCacheReachLogsEveryReach(t *testing.T) {
	tests := []struct {
		name  string
		reach *filesafe.Reach
		want  []string
	}{
		{name: "owner only"},
		{
			name:  "owning group",
			reach: &filesafe.Reach{Kind: filesafe.ReachDir, Principals: filesafe.PrincipalOwningGroup},
			want:  []string{reachWarning("directory reachable by owning group")},
		},
		{
			name:  "unproven, nothing observed",
			reach: &filesafe.Reach{Kind: filesafe.ReachUnproven},
			want:  []string{reachWarning("reach unproven")},
		},
		{
			name:  "unproven, everyone observed",
			reach: &filesafe.Reach{Kind: filesafe.ReachUnproven, Principals: filesafe.PrincipalEveryone},
			want:  []string{reachWarning("reach unproven; observed everyone")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogs(t, slog.LevelWarn)
			warnCacheReach(tt.reach)
			if got := recordsAfterTime(t, logs.String()); !slices.Equal(got, tt.want) {
				t.Errorf("records = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestVerifyDirReadOnly(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root bypasses file mode permissions")
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, "readonly")
	if err := os.MkdirAll(dir, 0o500); err != nil {
		t.Fatalf("setup: %v", err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()

	err := verifyDir(t.Context(), dir, 5*time.Second)
	if err == nil {
		t.Error("expected verifyDir on read-only dir to return an error")
	}
}

// TestVerifyDirFailsWhenTheFirstWriteFails pins the probe to a real write: a
// directory that accepts a create but no data, as a full or over-quota
// /cache does, fails at filesafe's "write probe file" phase. RLIMIT_FSIZE=0
// makes that directory for any UID; it binds the whole process, so the check
// runs in a child, and Go ignores the SIGXFSZ the write raises.
func TestVerifyDirFailsWhenTheFirstWriteFails(t *testing.T) {
	if os.Getenv(fsizeChildEnv) != "" {
		var lim syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
			t.Fatal(err)
		}
		soft := lim.Cur
		lim.Cur = 0
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
			t.Fatal(err)
		}
		// Lifted again after the test: a coverage build writes its counters at exit.
		defer func() {
			lim.Cur = soft
			_ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim)
		}()
		err := verifyDir(t.Context(), t.TempDir(), 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "write probe file") {
			t.Fatalf("verifyDir on a directory that takes no data: error = %v, want the write probe file phase", err)
		}
		return
	}
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), fsizeChildEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("child: %v\n%s", err, out)
	}
}

// fsizeChildEnv marks TestVerifyDirFailsWhenTheFirstWriteFails's child.
const fsizeChildEnv = "FCLONES_TEST_FSIZE_CHILD"

// TestVerifyDirLeavesExistingFilesAlone pins the probe to files it made
// itself: a reused /cache holding a .write_test file, or a .write_test
// symlink to a file elsewhere, keeps both with their contents, and the
// probe leaves nothing behind.
func TestVerifyDirLeavesExistingFilesAlone(t *testing.T) {
	t.Parallel()
	const contents = "operator data\n"
	t.Run("regular file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		sentinel := filepath.Join(dir, ".write_test")
		if err := os.WriteFile(sentinel, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := verifyDir(t.Context(), dir, 5*time.Second); err != nil {
			t.Fatalf("verifyDir: %v", err)
		}

		if got, err := os.ReadFile(sentinel); err != nil || string(got) != contents {
			t.Errorf("existing .write_test after verifyDir = %q, %v; want %q kept", got, err, contents)
		}
		assertEntries(t, dir, ".write_test")
	})
	t.Run("symlink", func(t *testing.T) {
		t.Parallel()
		dir, elsewhere := t.TempDir(), t.TempDir()
		target := filepath.Join(elsewhere, "target")
		if err := os.WriteFile(target, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, ".write_test")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		if err := verifyDir(t.Context(), dir, 5*time.Second); err != nil {
			t.Fatalf("verifyDir: %v", err)
		}

		if got, err := os.ReadFile(target); err != nil || string(got) != contents {
			t.Errorf(".write_test symlink target after verifyDir = %q, %v; want %q kept", got, err, contents)
		}
		if got, err := os.Readlink(link); err != nil || got != target {
			t.Errorf(".write_test symlink after verifyDir = %q, %v; want it kept, pointing at %q", got, err, target)
		}
		assertEntries(t, dir, ".write_test")
	})
}

// assertEntries fails t unless dir holds exactly the names want.
func assertEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !slices.Equal(got, want) {
		t.Errorf("entries of %s = %q, want %q", dir, got, want)
	}
}

// --- Tests: getEnv ---

// --- Tests: loadConfig error paths (direct, no subprocess needed) ---

func TestLoadConfigErrorOnInvalidAction(t *testing.T) {
	setCleanFclonesEnv(t)
	t.Setenv("FCLONES_ACTION", "shell")

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected error for invalid action")
	}
	if !strings.Contains(err.Error(), "invalid FCLONES_ACTION") {
		t.Errorf("error = %q, want to contain 'invalid FCLONES_ACTION'", err)
	}
	if strings.Contains(err.Error(), "shell") {
		t.Errorf("error = %q carries the rejected value", err)
	}
}

func TestLoadConfigErrorOnDangerousArgs(t *testing.T) {
	tests := []struct {
		name   string
		envVar string
		value  string
	}{
		{"--transform in FCLONES_ARGS", "FCLONES_ARGS", "--transform=/bin/sh"},
		{"--in-place in FCLONES_ARGS", "FCLONES_ARGS", "--in-place"},
		{"--no-copy in FCLONES_ARGS", "FCLONES_ARGS", "--no-copy=true"},
		{"--transform in FCLONES_ACTION_ARGS", "FCLONES_ACTION_ARGS", "--transform /bin/rm"},
		{"case-insensitive --TRANSFORM", "FCLONES_ARGS", "--TRANSFORM=evil"},
		{"flag buried mid-args", "FCLONES_ARGS", "--min-size 1024 --transform x --threads 4"},
		{"--transform in FCLONES_SCAN_PATHS", "FCLONES_SCAN_PATHS", "/scandir --transform /evil"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setCleanFclonesEnv(t)
			t.Setenv(tt.envVar, tt.value)

			_, err := loadConfig()
			if err == nil {
				t.Fatalf("loadConfig(%s=%q) should return error", tt.envVar, tt.value)
			}
			if !strings.Contains(err.Error(), "dangerous flag") {
				t.Errorf("error = %q, want to contain 'dangerous flag'", err)
			}
		})
	}
}

func TestLoadConfigErrorOnUnterminatedQuote(t *testing.T) {
	setCleanFclonesEnv(t)
	t.Setenv("FCLONES_ARGS", `--path "/unterminated`)

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected error for unterminated quote")
	}
	if !strings.Contains(err.Error(), "invalid argument syntax") {
		t.Errorf("error = %q, want to contain 'invalid argument syntax'", err)
	}
}

func TestLoadConfigAllowUnsafeBypassesGuardrails(t *testing.T) {
	setCleanFclonesEnv(t)
	t.Setenv("FCLONES_ARGS", "--transform /usr/bin/strip")
	t.Setenv("ALLOW_UNSAFE_ARGS", "true")

	_, err := loadConfig()
	if err != nil {
		t.Errorf("loadConfig with ALLOW_UNSAFE=true should succeed, got: %v", err)
	}
}

func TestLoadConfigAllowUnsafeRejectsInvalidArgSyntax(t *testing.T) {
	tests := []struct {
		name   string
		envVar string
		value  string
	}{
		{"unterminated quote in FCLONES_ARGS", "FCLONES_ARGS", `--path "/unterminated`},
		{"unterminated quote in FCLONES_ACTION_ARGS", "FCLONES_ACTION_ARGS", `--exclude 'half`},
		{"trailing backslash in FCLONES_SCAN_PATHS", "FCLONES_SCAN_PATHS", `/scandir\`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setCleanFclonesEnv(t)
			t.Setenv("ALLOW_UNSAFE_ARGS", "true")
			t.Setenv(tt.envVar, tt.value)

			_, err := loadConfig()
			if err == nil {
				t.Fatalf("loadConfig(ALLOW_UNSAFE=true, %s=%q) error = nil, want a syntax error", tt.envVar, tt.value)
			}
			if !strings.Contains(err.Error(), "invalid argument syntax") {
				t.Errorf("error = %q, want it to contain 'invalid argument syntax'", err)
			}
			if !strings.Contains(err.Error(), tt.envVar) {
				t.Errorf("error = %q, want it to name the offending env var %q", err, tt.envVar)
			}
		})
	}
}

func TestLoadConfigScanTimeoutNonPositive(t *testing.T) {
	t.Run("zero disables the per-phase timeout", func(t *testing.T) {
		for _, v := range []string{"0", "0s"} {
			setCleanFclonesEnv(t)
			t.Setenv("SCAN_TIMEOUT", v)

			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig with SCAN_TIMEOUT=%q returned %v, want nil (0 = no timeout)", v, err)
			}
			if cfg.PhaseTimeout != 0 {
				t.Errorf("PhaseTimeout = %v for %q, want 0 (no timeout)", cfg.PhaseTimeout, v)
			}
		}
	})
}

// TestLoadConfigRejectedValuesStayOutOfErrorsAndLogs pins that a rejected
// setting is named by its key, or an argument by its position, never by what
// was set: an operator can paste a credential into the wrong variable, and
// the startup error and its log records reach the log (rule 10.2). Each case
// pins the one record the value leaves, by message, level and its whole key
// set, so a value restored under any key fails, and pins the refusal or the
// fallback the value leads to. leak lists every spelling of the value a
// record could carry: a parsed duration renders differently from its input.
func TestLoadConfigRejectedValuesStayOutOfErrorsAndLogs(t *testing.T) {
	const canary = "pasted-credential-canary"
	refused := []string{"env", "position", "remedy", logKeyOutcome}
	for _, tc := range []struct {
		env, value, msg string
		leak            []string
		keys            []string          // every attribute key the record carries
		attrs           map[string]string // exact rendered values among keys
		level           slog.Level
		wantErr         string // "" means the start goes on, at the default
	}{
		{
			env: "SCAN_TIMEOUT", value: canary, msg: "invalid SCAN_TIMEOUT, using its default", level: slog.LevelWarn,
			keys: []string{"want", "default"}, attrs: map[string]string{"default": "12h0m0s"},
		},
		{
			env: "SCAN_TIMEOUT", value: "-7h13m", leak: []string{"7h13m"}, msg: "invalid SCAN_TIMEOUT, using its default", level: slog.LevelWarn,
			keys: []string{"want", "default"}, attrs: map[string]string{"default": "12h0m0s"},
		},
		{
			env: "SCAN_INTERVAL", value: canary, msg: "scheduler.interval.unreadable", level: slog.LevelError,
			keys: []string{"want", "name", "default"}, attrs: map[string]string{"name": "SCAN_INTERVAL", "default": "3h0m0s"},
		},
		{
			env: "SCAN_INTERVAL", value: "-41m", leak: []string{"41m"}, msg: "scheduler.interval.negative", level: slog.LevelError,
			keys: []string{"want", "name", "default"}, attrs: map[string]string{"name": "SCAN_INTERVAL", "default": "3h0m0s"},
		},
		{
			env: "FCLONES_ACTION", value: canary, msg: "invalid FCLONES_ACTION", level: slog.LevelError,
			keys: []string{"want", logKeyOutcome}, wantErr: "invalid FCLONES_ACTION",
		},
		{
			env: "FCLONES_SCAN_PATHS", value: `"` + canary + `\`, msg: "invalid argument syntax", level: slog.LevelError,
			keys: []string{"env", "remedy", logKeyOutcome, "error", "byte"}, attrs: map[string]string{"byte": "1"},
			wantErr: "invalid argument syntax in FCLONES_SCAN_PATHS",
		},
		{
			env: "FCLONES_SCAN_PATHS", value: `"" ''`, leak: []string{`""`, `''`},
			msg: "FCLONES_SCAN_PATHS resolved to no scan targets; fclones will have no path to scan", level: slog.LevelWarn,
			keys: []string{"remedy"},
		},
		{
			env: "FCLONES_ARGS", value: "--name '*.mp4' " + canary, msg: "positional argument not allowed", level: slog.LevelError,
			keys: refused, attrs: map[string]string{"position": "3"}, wantErr: "argument 3 of FCLONES_ARGS",
		},
		{
			env: "FCLONES_ARGS", value: "--hidden " + canary, msg: "positional argument not allowed", level: slog.LevelError,
			keys: refused, attrs: map[string]string{"position": "2"}, wantErr: "argument 2 of FCLONES_ARGS",
		},
		{
			env: "FCLONES_ARGS", value: "--hidden --" + canary, msg: "unknown fclones option", level: slog.LevelError,
			keys: refused, attrs: map[string]string{"position": "2"}, wantErr: "argument 2 of FCLONES_ARGS",
		},
		{
			env: "FCLONES_ARGS", value: "--cache=" + canary, msg: "wrapper-owned flag not allowed", level: slog.LevelError,
			keys: append([]string{"flag"}, refused...), attrs: map[string]string{"flag": "--cache", "position": "1"},
			wantErr: "argument 1 of FCLONES_ARGS",
		},
		{
			env: "FCLONES_ARGS", value: "-f" + canary, msg: "wrapper-owned flag not allowed", level: slog.LevelError,
			keys: append([]string{"flag"}, refused...), attrs: map[string]string{"flag": "-f", "position": "1"},
			wantErr: "argument 1 of FCLONES_ARGS",
		},
		{
			env: "FCLONES_ARGS", value: "--transform=" + canary, msg: "dangerous flag not allowed", level: slog.LevelError,
			keys: append([]string{"flag"}, refused...), attrs: map[string]string{"flag": "--transform", "position": "1"},
			wantErr: "dangerous flag --transform not allowed in FCLONES_ARGS at argument 1",
		},
		{
			env: "FCLONES_ARGS", value: `--name "` + canary, msg: "invalid argument syntax", level: slog.LevelError,
			keys: []string{"env", "remedy", logKeyOutcome, "error", "byte"}, attrs: map[string]string{"env": "FCLONES_ARGS", "byte": "8"},
			wantErr: "invalid argument syntax in FCLONES_ARGS",
		},
		{
			env: "FCLONES_ACTION_ARGS", value: canary + "\\", msg: "invalid argument syntax", level: slog.LevelError,
			keys:    []string{"env", "remedy", logKeyOutcome, "error", "byte"},
			attrs:   map[string]string{"env": "FCLONES_ACTION_ARGS", "byte": strconv.Itoa(len(canary) + 1)},
			wantErr: "invalid argument syntax in FCLONES_ACTION_ARGS",
		},
	} {
		t.Run(tc.env+"="+tc.value, func(t *testing.T) {
			setCleanFclonesEnv(t)
			t.Setenv(tc.env, tc.value)
			rec := capture.Default(t)
			leaks := append([]string{canary}, tc.leak...)
			cfg, err := loadConfig()

			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("loadConfig error = %v, want the start to go on", err)
			case tc.wantErr == "" && tc.env == "SCAN_INTERVAL" && (cfg.Interval != defaultInterval || cfg.Mode != modeBuiltin):
				t.Errorf("SCAN_INTERVAL=%q gave %s %s, want the %s default in built-in mode", tc.value, cfg.Interval, cfg.Mode, defaultInterval)
			case tc.wantErr == "" && tc.env == "SCAN_TIMEOUT" && cfg.PhaseTimeout != defaultScanTimeout:
				t.Errorf("SCAN_TIMEOUT=%q gave %s, want the %s default", tc.value, cfg.PhaseTimeout, defaultScanTimeout)
			case tc.wantErr != "" && err == nil:
				t.Fatal("loadConfig accepted the value, want a refusal")
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Errorf("loadConfig error = %q, want it to contain %q", err, tc.wantErr)
			}
			if err != nil && containsAny(err.Error(), leaks) {
				t.Errorf("error = %q carries the rejected value", err)
			}

			msg := capture.Message(tc.msg)
			if n := rec.CountExact(tc.msg); n != 1 {
				t.Fatalf("records %q = %d, want 1; messages: %q", tc.msg, n, rec.Messages())
			}
			if n := rec.CountLevel(tc.level, tc.msg); n != 1 {
				t.Errorf("record %q at %s = %d, want 1", tc.msg, tc.level, n)
			}
			for _, r := range rec.Records() {
				if r.Message != tc.msg {
					continue
				}
				var keys []string
				r.Attrs(func(a slog.Attr) bool {
					keys = append(keys, a.Key)
					return true
				})
				if !slices.Equal(slices.Sorted(slices.Values(keys)), slices.Sorted(slices.Values(tc.keys))) {
					t.Errorf("record %q keys = %q, want %q", tc.msg, keys, tc.keys)
				}
			}
			for key, want := range tc.attrs {
				if got, _ := rec.AttrValueExact(msg, capture.AttrName(key)); got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			for _, r := range rec.Records() {
				if containsAny(r.Message, leaks) {
					t.Errorf("message %q carries the rejected value", r.Message)
				}
				r.Attrs(func(a slog.Attr) bool {
					if containsAny(a.Value.String(), leaks) {
						t.Errorf("record %q attribute %s = %q carries the rejected value", r.Message, a.Key, a.Value)
					}
					return true
				})
			}
		})
	}
}

// TestSetupLogger_rejectedLevelStaysOutOfStderr pins the LOG_LEVEL fallback
// record. setupLogger installs its own handler on os.Stderr, so stderr is
// read instead of a recorder.
func TestSetupLogger_rejectedLevelStaysOutOfStderr(t *testing.T) {
	const canary = "pasted-credential-canary"
	capture.SwapDefault(t, slog.Default())
	t.Setenv("LOG_LEVEL", canary)
	out := stderrOf(t, func() { setupLogger() })
	var line string
	for l := range strings.Lines(out) {
		if strings.Contains(l, `msg="unrecognized LOG_LEVEL, defaulting to info"`) {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("stderr = %q, want the unrecognized LOG_LEVEL warning", out)
	}
	if want := `level=WARN msg="unrecognized LOG_LEVEL, defaulting to info" want="debug, info, warn or error"`; !strings.Contains(line, want) {
		t.Errorf("warning = %q, want it to contain %q", line, want)
	}
	if strings.Contains(out, canary) {
		t.Errorf("stderr carries the rejected value: %q", out)
	}
	if !slog.Default().Enabled(t.Context(), slog.LevelInfo) || slog.Default().Enabled(t.Context(), slog.LevelDebug) {
		t.Error("unrecognized LOG_LEVEL did not fall back to info")
	}
}

// A setting that falls back to its default says so under every LOG_LEVEL, which
// counts again once the settings are read.
func TestBootstrapTellsAFallbackUnderEveryLevel(t *testing.T) {
	capture.SwapDefault(t, slog.Default())
	setCleanFclonesEnv(t)
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("SCAN_TIMEOUT", "-7h13m")
	out := stderrOf(t, func() { _, _ = bootstrap(t.Context()) })

	want := ` level=WARN msg="invalid SCAN_TIMEOUT, using its default" want="a positive Go duration such as 12h, or 0 for no limit" default=12h0m0s` + "\n"
	if strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, want) {
		t.Errorf("stderr = %q, want one warning, %q", out, want)
	}
	if strings.Contains(out, "7h13m") || strings.Contains(out, "level=INFO") {
		t.Errorf("stderr = %q, want no value and no line below the level", out)
	}
	if slog.Default().Enabled(t.Context(), slog.LevelWarn) {
		t.Error("LOG_LEVEL=error no longer counts after the settings are read")
	}
}

func containsAny(s string, subs []string) bool {
	return slices.ContainsFunc(subs, func(sub string) bool { return strings.Contains(s, sub) })
}

// --- Tests: parseAction ---

func TestParseAction(t *testing.T) {
	t.Parallel()
	t.Run("valid actions", func(t *testing.T) {
		for _, tc := range []struct {
			input string
			want  action
		}{
			{"group", actionGroup},
			{"remove", actionRemove},
			{"link", actionLink},
			{"dedupe", actionDedupe},
		} {
			got, err := parseAction(tc.input)
			if err != nil {
				t.Errorf("parseAction(%q): unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Errorf("parseAction(%q) = %q, want %q", tc.input, got, tc.want)
			}
		}
	})

	t.Run("invalid actions", func(t *testing.T) {
		for _, input := range []string{"", "delete", "exec"} {
			_, err := parseAction(input)
			if err == nil {
				t.Errorf("parseAction(%q): expected error", input)
			}
			if err != nil && !strings.Contains(err.Error(), "invalid FCLONES_ACTION") {
				t.Errorf("parseAction(%q) error = %q, want to contain 'invalid FCLONES_ACTION'", input, err)
			}
		}
	})
}

func TestProperty_LoadConfigValidActions(t *testing.T) {
	setCleanFclonesEnv(t)
	rapid.Check(t, func(rt *rapid.T) {
		action := rapid.SampledFrom([]string{"group", "remove", "link", "dedupe"}).Draw(rt, "action")
		t.Setenv("FCLONES_ACTION", action)
		t.Setenv("FCLONES_ARGS", "")
		t.Setenv("FCLONES_ACTION_ARGS", "")
		cfg, err := loadConfig()
		if err != nil {
			rt.Fatalf("loadConfig: %v", err)
		}
		if _, err := parseAction(string(cfg.Action)); err != nil {
			rt.Fatalf("loadConfig returned disallowed action %q", cfg.Action)
		}
	})
}

// TestVerifyDirWithProbeStartsNoProbeUnderACancelledContext pins that a
// cancelled start runs no filesystem check and reports a cancellation, not a
// timeout. synctest.Wait lets any probe goroutine that was started run before
// the check.
func TestVerifyDirWithProbeStartsNoProbeUnderACancelledContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		var ran atomic.Bool
		probe := func(context.Context, string) (*filesafe.Reach, error) {
			ran.Store(true)
			return nil, nil
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := verifyDirWithProbe(ctx, dir, 5*time.Second, probe)
		synctest.Wait()
		if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("verifyDirWithProbe with a cancelled context: error = %v, want context.Canceled only", err)
		}
		if ran.Load() {
			t.Error("verifyDirWithProbe ran the probe under a cancelled context")
		}
	})
}

func TestVerifyDirWithProbeBoundsHungProbeByTimeout(t *testing.T) {
	t.Parallel()
	// Runs in a synctest bubble so the bound is asserted exactly: inside the
	// bubble time.Since reads the fake clock, so elapsed equals the timeout
	// to the nanosecond.
	//
	// Bubble-safe: the probe goroutine parks on a channel receive (durably
	// blocking, so the clock can advance) and the release runs inside the
	// bubble, immediately before synctest.Test returns.
	synctest.Test(t, func(t *testing.T) {
		// A live parent context: the function's own timeout, not parent
		// cancellation, must bound a hung probe.
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		hungProbe := func(context.Context, string) (*filesafe.Reach, error) {
			<-release
			return nil, nil
		}

		const timeout = 50 * time.Millisecond
		start := time.Now()
		_, err := verifyDirWithProbe(t.Context(), t.TempDir(), timeout, hungProbe)
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("verifyDirWithProbe with a hung probe and live parent: expected a timeout error, got nil")
		}
		if !strings.Contains(err.Error(), "timed out") || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("verifyDirWithProbe error = %q, want a timed out error wrapping context.DeadlineExceeded", err)
		}
		if elapsed != timeout {
			t.Errorf("verifyDirWithProbe took %s, want exactly the %s timeout", elapsed, timeout)
		}
	})
}

// --- Tests: setupLogger ---

func TestSetupLoggerLevels(t *testing.T) {
	capture.SwapDefault(t, slog.Default())
	ctx := t.Context()

	tests := []struct {
		name  string
		level string
		want  slog.Level
	}{
		{"debug", "debug", slog.LevelDebug},
		{"info", "info", slog.LevelInfo},
		{"warn", "warn", slog.LevelWarn},
		{"warning alias", "warning", slog.LevelWarn},
		{"error", "error", slog.LevelError},
		{"uppercase recognized", "ERROR", slog.LevelError},
		{"surrounding whitespace", "  info  ", slog.LevelInfo},
		{"unrecognized defaults to info", "bogus", slog.LevelInfo},
		{"empty defaults to info", "", slog.LevelInfo},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", tt.level)
			setupLogger()
			d := slog.Default()
			if !d.Enabled(ctx, tt.want) {
				t.Errorf("LOG_LEVEL=%q: Enabled(%v) = false, want the handler to log at its configured level", tt.level, tt.want)
			}
			if d.Enabled(ctx, tt.want-1) {
				t.Errorf("LOG_LEVEL=%q: Enabled(%v) = true, want levels below %v suppressed", tt.level, tt.want-1, tt.want)
			}
		})
	}
}

// TestVerifyDirRefusesAFileInPlaceOfTheFolder pins a root-safe start
// refusal: a regular file where the folder should be is refused as not a
// directory, and the error names no path.
func TestVerifyDirRefusesAFileInPlaceOfTheFolder(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("setup: os.WriteFile: %v", err)
	}

	err := verifyDir(t.Context(), file, 5*time.Second)

	if !errors.Is(err, filesafe.ErrNotDirectory) {
		t.Fatalf("verifyDir(%q) error = %v, want filesafe.ErrNotDirectory", file, err)
	}
	if strings.Contains(err.Error(), file) {
		t.Errorf("verifyDir(%q) error = %q, want no path in it", file, err)
	}
}

func TestLoadConfigWarnsOnEmptyScanPaths(t *testing.T) {
	setCleanFclonesEnv(t)
	// Whitespace is non-empty (so getEnv returns it rather than the
	// default) but parses to zero tokens, hitting the "no scan targets"
	// branch.
	t.Setenv("FCLONES_SCAN_PATHS", "   ")

	logs := captureLogs(t, slog.LevelWarn)

	if _, err := loadConfig(); err != nil {
		t.Fatalf("loadConfig with whitespace FCLONES_SCAN_PATHS: unexpected error: %v", err)
	}
	if !strings.Contains(logs.String(), "resolved to no scan targets") {
		t.Errorf("loadConfig did not warn that scan paths resolved to no targets; logs = %q", logs.String())
	}
}

func TestParseInterval(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		raw          string
		wantInterval time.Duration
		wantMode     runMode
	}{
		{"empty falls back to default built-in", "", defaultInterval, modeBuiltin},
		{"whitespace only falls back to default built-in", "   ", defaultInterval, modeBuiltin},
		{"off selects external with default interval", "off", defaultInterval, modeExternal},
		{"disabled alias selects external", "disabled", defaultInterval, modeExternal},
		{"uppercase OFF selects external", "OFF", defaultInterval, modeExternal},
		{"positive duration sets built-in cadence", "90m", 90 * time.Minute, modeBuiltin},
		{"zero selects run-once with default interval", "0", defaultInterval, modeOnce},
		{"zero seconds selects run-once", "0s", defaultInterval, modeOnce},
		{"negative falls back to default built-in", "-1h", defaultInterval, modeBuiltin},
		{"unparseable falls back to default built-in", "not-a-duration", defaultInterval, modeBuiltin},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotInterval, gotMode := parseInterval(tt.raw)
			if gotInterval != tt.wantInterval {
				t.Errorf("parseInterval(%q) interval = %s, want %s", tt.raw, gotInterval, tt.wantInterval)
			}
			if gotMode != tt.wantMode {
				t.Errorf("parseInterval(%q) mode = %s, want %s", tt.raw, gotMode, tt.wantMode)
			}
		})
	}
}

func TestRunModeString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		want string
		mode runMode
	}{
		{"built-in", modeBuiltin},
		{"external", modeExternal},
		{"once", modeOnce},
	}
	for _, tt := range tests {
		if got := tt.mode.String(); got != tt.want {
			t.Errorf("runMode(%d).String() = %q, want %q", int(tt.mode), got, tt.want)
		}
	}
}

func TestRunModeStringPanicsOnUnknown(t *testing.T) {
	t.Parallel()
	defer func() {
		if r := recover(); r == nil {
			t.Error("runMode(99).String(): expected panic on unhandled value, got none")
		}
	}()
	_ = runMode(99).String()
}

func TestLoadConfigTagsConfigErrorOutcome(t *testing.T) {
	tests := []struct {
		name   string
		envVar string
		value  string
		unsafe bool
	}{
		{"invalid action", "FCLONES_ACTION", "shell", false},
		{"dangerous flag", "FCLONES_ARGS", "--transform /bin/rm", false},
		{"invalid arg syntax", "FCLONES_ARGS", "--path \"/unterminated", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setCleanFclonesEnv(t)
			if tt.unsafe {
				t.Setenv("ALLOW_UNSAFE_ARGS", "true")
			}
			t.Setenv(tt.envVar, tt.value)

			logs := captureLogs(t, slog.LevelError)

			if _, err := loadConfig(); err == nil {
				t.Fatalf("loadConfig(%s=%q) error = nil, want a config error", tt.envVar, tt.value)
			}
			if got := logs.String(); !strings.Contains(got, "outcome=config_error") {
				t.Errorf("loadConfig(%s=%q) log = %q, want the outcome=config_error attr so the outcome=~\".+\" dashboard query catches startup config faults", tt.envVar, tt.value, got)
			}
		})
	}
}
