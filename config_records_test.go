package main

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/cplieger/go/core/slogx/capture"
)

// TestLoadConfig_refusalRecordsLocateAndRemedy pins what an operator reads in
// the one record a refused or replaced setting leaves, since the returned
// error never reaches the log: the level, the setting, where in it the fault
// is (a 1-based token position, or for a quoting fault the 1-based byte of
// the unmatched quote or trailing backslash), what to do instead, and the
// startup outcome.
func TestLoadConfig_refusalRecordsLocateAndRemedy(t *testing.T) {
	tests := []struct {
		name, env, value, msg string
		level                 slog.Level
		attrs                 map[string]string // exact rendered values
		contains              map[string][]string
	}{
		{
			name: "unmatched quote", env: "FCLONES_ARGS", value: `--name "abc`,
			msg: "invalid argument syntax", level: slog.LevelError,
			attrs:    map[string]string{"env": "FCLONES_ARGS", "byte": "8", logKeyOutcome: "config_error"},
			contains: map[string][]string{"remedy": {"close the quote"}},
		},
		{
			name: "trailing backslash", env: "FCLONES_SCAN_PATHS", value: `/scandir\`,
			msg: "invalid argument syntax", level: slog.LevelError,
			attrs:    map[string]string{"env": "FCLONES_SCAN_PATHS", "byte": "9", logKeyOutcome: "config_error"},
			contains: map[string][]string{"remedy": {"backslash"}},
		},
		{
			name: "dangerous flag", env: "FCLONES_ARGS", value: "--min 1 --transform x",
			msg: "dangerous flag not allowed", level: slog.LevelError,
			attrs:    map[string]string{"env": "FCLONES_ARGS", "flag": "--transform", "position": "3", logKeyOutcome: "config_error"},
			contains: map[string][]string{"remedy": {"ALLOW_UNSAFE_ARGS=true"}},
		},
		{
			name: "wrapper-owned flag", env: "FCLONES_ARGS", value: "--threads 2 --cache",
			msg: "wrapper-owned flag not allowed", level: slog.LevelError,
			attrs:    map[string]string{"env": "FCLONES_ARGS", "flag": "--cache", "position": "3", logKeyOutcome: "config_error"},
			contains: map[string][]string{"remedy": {"--cache", "-f json"}},
		},
		{
			name: "positional word", env: "FCLONES_ARGS", value: "--name a b",
			msg: "positional argument not allowed", level: slog.LevelError,
			attrs:    map[string]string{"env": "FCLONES_ARGS", "position": "3", logKeyOutcome: "config_error"},
			contains: map[string][]string{"remedy": {"--name '*.mp4' --name '*.mkv'", "FCLONES_SCAN_PATHS"}},
		},
		{
			name: "end-of-options marker", env: "FCLONES_ARGS", value: "--hidden --",
			msg: "end-of-options marker not allowed", level: slog.LevelError,
			attrs:    map[string]string{"env": "FCLONES_ARGS", "position": "2", logKeyOutcome: "config_error"},
			contains: map[string][]string{"remedy": {"FCLONES_SCAN_PATHS"}},
		},
		{
			name: "unknown option", env: "FCLONES_ARGS", value: "--hidden --bogus",
			msg: "unknown fclones option", level: slog.LevelError,
			attrs:    map[string]string{"env": "FCLONES_ARGS", "position": "2", logKeyOutcome: "config_error"},
			contains: map[string][]string{"remedy": {"fclones group --help"}},
		},
		{
			name: "invalid action", env: "FCLONES_ACTION", value: "bogus",
			msg: "invalid FCLONES_ACTION", level: slog.LevelError,
			attrs: map[string]string{"want": "group, remove, link or dedupe", logKeyOutcome: "config_error"},
		},
		{
			name: "no scan targets", env: "FCLONES_SCAN_PATHS", value: "   ",
			msg: "FCLONES_SCAN_PATHS resolved to no scan targets; fclones will have no path to scan", level: slog.LevelWarn,
			contains: map[string][]string{"remedy": {"FCLONES_SCAN_PATHS", "directory", "/scandir"}},
		},
		{
			name: "unparseable interval", env: "SCAN_INTERVAL", value: "bogus",
			msg: "cannot parse interval, using default", level: slog.LevelWarn,
			attrs:    map[string]string{"name": "SCAN_INTERVAL", "default": "3h0m0s"},
			contains: map[string][]string{"want": {"positive Go duration", "0", "off", "disabled"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setCleanFclonesEnv(t)
			t.Setenv(tc.env, tc.value)
			rec := capture.Default(t)
			_, _ = loadConfig()

			msg := capture.Message(tc.msg)
			if n := rec.CountExact(tc.msg); n != 1 {
				t.Fatalf("records %q = %d, want 1; messages: %q", tc.msg, n, rec.Messages())
			}
			if n := rec.CountLevel(tc.level, tc.msg); n != 1 {
				t.Errorf("record %q at %s = %d, want 1", tc.msg, tc.level, n)
			}
			for key, want := range tc.attrs {
				if got, ok := rec.AttrValueExact(msg, capture.AttrName(key)); !ok || got != want {
					t.Errorf("%s = %q (present %t), want %q", key, got, ok, want)
				}
			}
			for key, subs := range tc.contains {
				got, ok := rec.AttrValueExact(msg, capture.AttrName(key))
				if !ok {
					t.Errorf("record %q has no %s", tc.msg, key)
					continue
				}
				for _, sub := range subs {
					if !strings.Contains(got, sub) {
						t.Errorf("%s = %q, want it to contain %q", key, got, sub)
					}
				}
			}
		})
	}
}
