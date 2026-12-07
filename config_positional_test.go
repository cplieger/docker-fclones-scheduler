package main

import (
	"strings"
	"testing"

	"github.com/cplieger/docker-fclones-scheduler/internal/fclonesflags"
)

// TestRejectPositionalArgs pins the positional-token gate. A bare token is
// accepted only directly after a flag, where clap reads it as that flag's
// value; anywhere else clap reads it as another input path, which is what
// makes FCLONES_ARGS="--name '*.mp4' '*.mkv'" fail the scan with
// "Can't access '/app/*.mkv'" (fclones issue #509). Quotes are stripped by
// args.Parse before this gate sees the tokens, so a quoted glob and a bare
// one are the same input here.
func TestRejectPositionalArgs(t *testing.T) {
	t.Parallel()

	allowed := []string{
		"",
		"--rf-over 1",
		"--min 1M --threads 4",
		"--name '*.mp4*'",               // one pattern, one flag
		"--name '*.mp4' --name '*.mkv'", // the repeat-the-flag fix
		"--name '*.{mp4,mkv}'",          // the one-glob fix
		"--name=*.mkv",                  // clap's =-joined spelling
		"-i --name '*.jpg'",             // boolean flag, then flag + value
		"--depth 3 --follow-links",      // value, then boolean flag
		"--name '-leading-dash*'",       // hyphen-leading tokens are left to clap
		"--transform 'exiv2 -d a $IN'",  // a quoted command is one token
	}
	for _, raw := range allowed {
		if err := rejectPositionalArgs(raw, "TEST_ENV", fclonesflags.Options("group"), "fclones group --help"); err != nil {
			t.Errorf("rejectPositionalArgs(%q, TEST_ENV) = %v, want nil", raw, err)
		}
	}

	rejected := []string{
		"--name '*.mp4*' '*.mkv'",            // issue #509, verbatim
		"--name '*.jpg' '*.png'",             // upstream's own README example
		"--name '*.mp4' '*.mkv' --threads 4", // buried in the middle
		"--name '*.mp4' /media/archive",      // would silently widen the scan
		"/media/archive",                     // a scan path in the wrong env var
		"--threads 4 leftover",               // a stray token after a consumed value
	}
	for _, raw := range rejected {
		err := rejectPositionalArgs(raw, "TEST_ENV", fclonesflags.Options("group"), "fclones group --help")
		if err == nil {
			t.Errorf("rejectPositionalArgs(%q, TEST_ENV) = nil, want a positional-argument error", raw)
			continue
		}
		if !strings.Contains(err.Error(), "positional argument not allowed") {
			t.Errorf("rejectPositionalArgs(%q, TEST_ENV) error = %q, want it to name the positional argument", raw, err)
		}
		if !strings.Contains(err.Error(), "TEST_ENV") {
			t.Errorf("rejectPositionalArgs(%q, TEST_ENV) error = %q, want it to name the env var", raw, err)
		}
	}
}

// TestLoadConfig_positionalArgsRejected verifies the gate holds at loadConfig
// level for both arg vars and in BOTH safety modes: ALLOW_UNSAFE_ARGS
// relaxes the dangerous-flag guardrails, not the wrapper's scan-path contract.
func TestLoadConfig_positionalArgsRejected(t *testing.T) {
	for _, envVar := range []string{"FCLONES_ARGS", "FCLONES_ACTION_ARGS"} {
		for _, unsafeMode := range []string{"false", "true"} {
			t.Run(envVar+"/allow_unsafe="+unsafeMode, func(t *testing.T) {
				setCleanFclonesEnv(t)
				t.Setenv(envVar, "--name '*.mp4*' '*.mkv'")
				t.Setenv("ALLOW_UNSAFE_ARGS", unsafeMode)

				_, err := loadConfig()
				if err == nil {
					t.Fatalf("loadConfig(%s=--name '*.mp4*' '*.mkv') = nil error, want the positional-argument rejection", envVar)
				}
				if want := "argument 3 of " + envVar; !strings.Contains(err.Error(), want) {
					t.Errorf("loadConfig(%s=--name '*.mp4*' '*.mkv') error = %q, want it to name the offending token by position (%q)", envVar, err, want)
				}
			})
		}
	}
}

// TestLoadConfig_operandsFollowHelpContract pins which word the gate takes as
// an option's value to the pinned fclones help (internal/fclonesflags
// testdata/help): only an option printed with a "<VALUE>" operand reads the
// next word, and only when its value is not attached with "=" or glued onto a
// short flag. Any other bare word is one more scan root to fclones, so it
// must stop the container.
func TestLoadConfig_operandsFollowHelpContract(t *testing.T) {
	tests := []struct {
		name, env, action, value string
		wantErr                  bool
	}{
		{"group boolean long then path", "FCLONES_ARGS", "remove", "--hidden /media/archive", true},
		{"group boolean short then path", "FCLONES_ARGS", "remove", "-. /media/archive", true},
		{"group boolean cluster then path", "FCLONES_ARGS", "remove", "-.L /media/archive", true},
		{"group value long then value", "FCLONES_ARGS", "remove", "--depth 3", false},
		{"group value short then value", "FCLONES_ARGS", "remove", "-d 3", false},
		{"group cluster ending in value flag then value", "FCLONES_ARGS", "remove", "-.d 3", false},
		{"group equals form then path", "FCLONES_ARGS", "remove", "--name=*.mkv /media/archive", true},
		{"group glued short value then path", "FCLONES_ARGS", "remove", "-d3 /media/archive", true},
		{"group glued short value then flag", "FCLONES_ARGS", "remove", "-d3 --hidden", false},
		{"double dash alone", "FCLONES_ARGS", "remove", "--", true},
		{"double dash after boolean", "FCLONES_ARGS", "remove", "--hidden --", true},
		{"double dash as an operand", "FCLONES_ARGS", "remove", "--name --", true},
		{"option the scan lacks then a value", "FCLONES_ARGS", "remove", "--min-size 1024", true},
		{"remove boolean then path", "FCLONES_ACTION_ARGS", "remove", "--dry-run /media/archive", true},
		{"remove value then value", "FCLONES_ACTION_ARGS", "remove", "--priority newest", false},
		{"link boolean long then path", "FCLONES_ACTION_ARGS", "link", "--soft /media/archive", true},
		{"link boolean short then path", "FCLONES_ACTION_ARGS", "link", "-s /media/archive", true},
		{"remove lacks link's --soft", "FCLONES_ACTION_ARGS", "remove", "--soft", true},
		{"dedupe value then value", "FCLONES_ACTION_ARGS", "dedupe", "--rf-over 2", false},
		{"dedupe double dash", "FCLONES_ACTION_ARGS", "dedupe", "-- /media/archive", true},
		{"group value long last, no value", "FCLONES_ARGS", "remove", "--hidden --name", true},
		{"group value short last, no value", "FCLONES_ARGS", "remove", "-d", true},
		{"group cluster ending in value flag last", "FCLONES_ARGS", "remove", "-.d", true},
		{"remove value last, no value", "FCLONES_ACTION_ARGS", "remove", "--priority", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setCleanFclonesEnv(t)
			t.Setenv("FCLONES_ACTION", tc.action)
			t.Setenv(tc.env, tc.value)
			_, err := loadConfig()
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("loadConfig(FCLONES_ACTION=%s %s=%q) error = %v, want error %t", tc.action, tc.env, tc.value, err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), tc.env) {
				t.Errorf("loadConfig(%s=%q) error = %q, want it to name %s", tc.env, tc.value, err, tc.env)
			}
		})
	}
}
