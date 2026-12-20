// Package main is the fclones-wrapper binary: an interval scheduler that runs
// fclones against mounted directories to find, hardlink, or remove duplicate files.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cplieger/docker-fclones-scheduler/internal/args"
	"github.com/cplieger/docker-fclones-scheduler/internal/fclonesflags"
	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx"
)

// --- Configuration ---

// config holds all user-configurable settings loaded from environment variables.
type config struct {
	// AllowedHosts is the ops listener's Host allowlist, from allowedHosts.
	AllowedHosts *httpserver.HostPolicy
	ScanPath     string
	Args         string
	Action       action
	ActionArgs   string
	// MetricsListenAddr is METRICS_LISTEN_ADDR read as httpserver.ListenAddr reads it;
	// empty opens no listener.
	MetricsListenAddr string
	Interval          time.Duration
	PhaseTimeout      time.Duration

	// Mode is derived from SCAN_INTERVAL (see parseInterval); Interval is
	// consulted only in modeBuiltin.
	Mode runMode
}

// runMode is how the long-running container schedules fclones scans, derived
// from SCAN_INTERVAL.
type runMode int

const (
	// modeBuiltin scans every config.Interval, at startup only when no scheduled
	// scan within one interval survived the restart.
	modeBuiltin runMode = iota
	// modeExternal idles until SIGTERM; scans are triggered out-of-band via
	// the `scan` subcommand.
	modeExternal
	// modeOnce runs exactly one scan+action then exits.
	modeOnce
)

var _ fmt.Stringer = runMode(0)

// String returns the human-readable mode name for log lines.
func (m runMode) String() string {
	switch m {
	case modeBuiltin:
		return "built-in"
	case modeExternal:
		return "external"
	case modeOnce:
		return "once"
	default:
		panic(fmt.Sprintf("unhandled runMode: %d", int(m)))
	}
}

// action represents a validated fclones subcommand.
type action string

const (
	actionGroup  action = "group"
	actionRemove action = "remove"
	actionLink   action = "link"
	actionDedupe action = "dedupe"
)

// validActions lists all accepted action values for error messages.
var validActions = []action{actionGroup, actionRemove, actionLink, actionDedupe}

// parseAction validates a raw string and returns the corresponding action.
// Returns an error if the string is not a recognised fclones subcommand.
func parseAction(s string) (action, error) {
	candidate := action(s)
	if slices.Contains(validActions, candidate) {
		return candidate, nil
	}
	names := make([]string, len(validActions))
	for i, a := range validActions {
		names[i] = string(a)
	}
	return "", fmt.Errorf("invalid FCLONES_ACTION (allowed: %s)", strings.Join(names, ", "))
}

var _ fmt.Stringer = action("")

// String returns the fclones subcommand name for the action.
func (a action) String() string { return string(a) }

const (
	// Configured via volume mounts, not env vars.
	scanDir  = "/scandir"
	cacheDir = "/cache"

	// lockFile serialises scans in-process and cross-process (a manual
	// `docker exec` racing the scheduled run); fclones shares /cache across
	// runs and concurrent scans could corrupt it.
	lockFile = cacheDir + "/.fclones.lock"

	// stampFile records when the last scheduled scan completed and whether it
	// succeeded. It lives on /cache so it survives a container recreate,
	// letting built-in mode skip the startup scan when a recent scan already
	// answered it; on a non-persistent /cache it degrades to always firing.
	stampFile = cacheDir + "/.docker-fclones-scheduler-last-run"

	// completedStampFile records every completed run of any trigger, so the
	// last-run and last-success series start from it after a restart.
	completedStampFile = cacheDir + "/.docker-fclones-scheduler-last-completed"

	// Bounds each captured subprocess stream so a chatty fclones cannot OOM
	// the container.
	streamCapBytes    = 1 << 20 // 1 MB
	logDetailCapBytes = 64 * 1024

	defaultInterval    = 3 * time.Hour
	defaultScanTimeout = 12 * time.Hour
)

// setupLogger installs a slog text handler that emits canonical logfmt
// (`time=... level=... msg=... k=v`) to stderr.
func setupLogger() {
	raw := envx.String(envx.K("LOG_LEVEL"))
	level, recognized := slogx.ParseLevel(raw, slog.LevelInfo)
	slogx.Setup(slogx.Options{Level: level})
	if !recognized {
		slog.Warn("unrecognized LOG_LEVEL, defaulting to info", "want", "debug, info, warn or error")
	}
}

// --- Environment ---

// envFclonesArgs is the setting whose options go to the scan.
const envFclonesArgs = "FCLONES_ARGS"

// errInvalidScanTimeout is the one refusal for a malformed and a negative
// SCAN_TIMEOUT: envx accepts a negative duration, and its reason does not say
// that zero means no timeout. It names the form, never the value, because an
// operator can paste a credential into the wrong variable and this error
// reaches the log.
var errInvalidScanTimeout = errors.New("invalid SCAN_TIMEOUT: want zero (no timeout) or a positive Go duration such as 12h")

// scanTimeoutKey is read at start and by the built-in health probe.
var scanTimeoutKey = envx.K("SCAN_TIMEOUT")

// allowUnsafeArgsKey switches the argument guardrails off.
var allowUnsafeArgsKey = envx.K("ALLOW_UNSAFE_ARGS")

// loadScanTimeout reads SCAN_TIMEOUT via envx.DurationStrict, defaulting to
// defaultScanTimeout when unset. Zero disables the per-phase deadline. A
// negative value is rejected as a likely typo rather than silently bricking
// the container with an already-expired context.
func loadScanTimeout() (time.Duration, error) {
	scanTimeout, ok, err := envx.DurationStrict(scanTimeoutKey)
	if err != nil {
		slog.Error("invalid SCAN_TIMEOUT", logKeyOutcome, "config_error", "error", errInvalidScanTimeout)
		return 0, errInvalidScanTimeout
	}
	if !ok {
		return defaultScanTimeout, nil
	}
	if scanTimeout < 0 {
		slog.Error("invalid SCAN_TIMEOUT", logKeyOutcome, "config_error", "error", errInvalidScanTimeout)
		return 0, errInvalidScanTimeout
	}
	return scanTimeout, nil
}

func loadConfig() (config, error) {
	actionStr := cmp.Or(envx.String(envx.K("FCLONES_ACTION")), string(actionGroup))
	parsedAction, parseErr := parseAction(actionStr)
	if parseErr != nil {
		slog.Error("invalid FCLONES_ACTION", "want", "group, remove, link or dedupe", logKeyOutcome, "config_error")
		return config{}, parseErr
	}

	scanPaths := cmp.Or(envx.String(envx.K("FCLONES_SCAN_PATHS")), scanDir)
	argsStr := envx.String(envx.K(envFclonesArgs))
	actionArgs := envx.String(envx.K("FCLONES_ACTION_ARGS"))
	if err := validateArgEnvs(argsStr, actionArgs, scanPaths, parsedAction); err != nil {
		return config{}, err
	}

	// A whitespace/quote-only value parses to zero tokens; warn so a missing
	// scan target is obvious at startup rather than a cryptic exec error.
	if parsed, perr := args.Parse(scanPaths); perr == nil && len(parsed) == 0 {
		slog.Warn("FCLONES_SCAN_PATHS resolved to no scan targets; fclones will have no path to scan",
			"remedy", "set FCLONES_SCAN_PATHS to at least one directory to scan, such as "+scanDir)
	}

	scanTimeout, timeoutErr := loadScanTimeout()
	if timeoutErr != nil {
		return config{}, timeoutErr
	}

	// SCAN_INTERVAL sets the built-in cadence; see parseInterval for sentinels.
	interval, mode := parseInterval(os.Getenv("SCAN_INTERVAL"))

	return config{
		Interval:          interval,
		Mode:              mode,
		ScanPath:          scanPaths,
		Args:              argsStr,
		Action:            parsedAction,
		ActionArgs:        actionArgs,
		PhaseTimeout:      scanTimeout,
		MetricsListenAddr: httpserver.ListenAddr(os.Getenv("METRICS_LISTEN_ADDR"), ""),
		AllowedHosts:      allowedHosts(os.Getenv("ALLOWED_HOSTS")),
	}, nil
}

// allowedHosts parses ALLOWED_HOSTS into the ops listener's Host allowlist. An
// entry no Host can match is dropped and logged by its one-based position,
// never its text, which can hold a credential; the other entries still apply.
func allowedHosts(raw string) *httpserver.HostPolicy {
	policy, refused := httpserver.ParseHostSetting("ALLOWED_HOSTS", httpserver.SplitHostSetting(raw))
	if len(refused.Setting) > 0 {
		positions := make([]int, len(refused.Setting))
		for i, index := range refused.Setting {
			positions[i] = index + 1
		}
		slog.Warn("ALLOWED_HOSTS entries dropped", "setting", "ALLOWED_HOSTS", "positions", positions,
			"want", "a bare host name or IP address, with no scheme, path, CIDR prefix or wildcard")
	}
	return policy
}

// parseInterval interprets SCAN_INTERVAL into the built-in scan interval and
// run mode: "off"/"disabled" select external mode, zero selects run-once,
// a positive duration sets the built-in cadence, and an empty, unparseable,
// or negative value falls back to defaultInterval in built-in mode.
func parseInterval(raw string) (interval time.Duration, mode runMode) {
	s := scheduler.ParseInterval(raw, defaultInterval,
		scheduler.WithZeroAsOnce(true), scheduler.WithName("SCAN_INTERVAL"),
		scheduler.WithIntervalLogger(slog.Default().With("want",
			"a positive Go duration such as 3h, 0 (run once), off or disabled (scans triggered with the scan command only)")))
	switch s.Mode {
	case scheduler.ModeExternal:
		return s.Interval, modeExternal
	case scheduler.ModeOnce:
		return s.Interval, modeOnce
	default:
		return s.Interval, modeBuiltin
	}
}

// Dangerous fclones flags that execute arbitrary commands or modify files in
// place.
const (
	flagTransform = "--transform"
	flagInPlace   = "--in-place"
	flagNoCopy    = "--no-copy"
)

// dangerousFlags run arbitrary commands or modify files in place, so they are
// refused unless ALLOW_UNSAFE_ARGS=true. Each must be an option the pinned
// fclones has (internal/fclonesflags/flags.txt, which the image build compares
// with the binary); a test pins that.
var dangerousFlags = []string{flagTransform, flagInPlace, flagNoCopy}

// wrapperOwnedFlags are fclones flags the wrapper itself appends
// (buildScanArgs): --cache shares the hash cache, --format is the JSON
// report contract DecodeReport is built against. Rejected in FCLONES_ARGS
// unconditionally (a contract, not a safety guardrail). -f is handled
// separately below since clap accepts -f json/-f=json/-fjson.
var wrapperOwnedFlags = []string{"--format", "--cache"}

// rejectWrapperOwnedArgs blocks wrapper-owned fclones flags (see
// wrapperOwnedFlags) in FCLONES_ARGS so a user config cannot silently break
// the report contract or redirect the shared cache.
func rejectWrapperOwnedArgs(raw string) error {
	parsed, err := parseArgString(raw, envFclonesArgs)
	if err != nil {
		return err
	}
	for i, arg := range parsed {
		lower := strings.ToLower(arg)
		// The refusal names the flag from this list, never the argument as
		// written, so a value glued onto it (-fjson, --cache=...) stays out of
		// the log.
		owned := ""
		if strings.HasPrefix(lower, "-f") && !strings.HasPrefix(lower, "--") {
			owned = "-f"
		}
		for _, flag := range wrapperOwnedFlags {
			if lower == flag || strings.HasPrefix(lower, flag+"=") {
				owned = flag
				break
			}
		}
		if owned != "" {
			slog.Error("wrapper-owned flag not allowed",
				"flag", owned, "position", i+1, "env", envFclonesArgs,
				"remedy", "remove it; the wrapper sets --cache and -f json itself", logKeyOutcome, "config_error")
			return fmt.Errorf("argument %d of FCLONES_ARGS is the wrapper-owned flag %s, which is not allowed (the wrapper sets --cache and -f json itself)", i+1, owned)
		}
	}
	return nil
}

// validateArgEnvs runs every startup gate over the three env vars that carry
// fclones arguments. Only the dangerous-flag denylist is relaxed by
// ALLOW_UNSAFE_ARGS; the wrapper-owned and positional-token checks are
// contracts, not safety guardrails, so they hold in both modes.
func validateArgEnvs(argsStr, actionArgs, scanPaths string, a action) error {
	// ALLOW_UNSAFE_ARGS accepts only the exact spelling "true"
	// (case-insensitive), not envx.Bool's tolerant 1/yes/on set, since it
	// disables command-injection guardrails.
	unsafeAllowed := strings.EqualFold(cmp.Or(envx.String(allowUnsafeArgsKey), "false"), "true")
	if unsafeAllowed {
		slog.Warn("unsafe flags allowed, command injection guardrails disabled",
			"env", allowUnsafeArgsKey.String())
	}
	for _, p := range []struct{ raw, env string }{
		{argsStr, envFclonesArgs},
		{actionArgs, "FCLONES_ACTION_ARGS"},
		{scanPaths, "FCLONES_SCAN_PATHS"},
	} {
		if unsafeAllowed {
			if _, err := parseArgString(p.raw, p.env); err != nil {
				return err
			}
			continue
		}
		if err := rejectDangerousArgs(p.raw, p.env); err != nil {
			return err
		}
	}

	if err := rejectWrapperOwnedArgs(argsStr); err != nil {
		return err
	}

	for _, p := range []struct{ raw, env string }{
		{argsStr, envFclonesArgs},
		{actionArgs, "FCLONES_ACTION_ARGS"},
	} {
		opts, helpCmd := operandOptions(p.env, a)
		if err := rejectPositionalArgs(p.raw, p.env, opts, helpCmd); err != nil {
			return err
		}
	}
	return nil
}

// operandOptions returns the pinned fclones options a flags-only env var is
// read against, each mapped to whether it takes its value from the next word.
// FCLONES_ACTION_ARGS reaches fclones only for link, remove and dedupe; under
// group it is unused and is read against all three, so a stray word in it
// still stops the container.
func operandOptions(envVar string, a action) (opts map[string]bool, helpCmd string) {
	if envVar == envFclonesArgs {
		return fclonesflags.Options(string(actionGroup)), "fclones group --help"
	}
	if a != actionGroup {
		return fclonesflags.Options(string(a)), "fclones " + string(a) + " --help"
	}
	opts = map[string]bool{}
	for _, cmd := range []action{actionRemove, actionLink, actionDedupe} {
		maps.Copy(opts, fclonesflags.Options(string(cmd)))
	}
	return opts, "fclones remove, link or dedupe --help"
}

// positionalRemedy is what to do instead of a bare word in a flags-only
// setting.
const positionalRemedy = "repeat the flag per value, e.g. --name '*.mp4' --name '*.mkv', or put folders to scan in FCLONES_SCAN_PATHS"

// rejectPositionalArgs blocks bare (non-flag) tokens in a flags-only env var:
// fclones reads a bare word as one more scan path (issue #509), so a stray
// directory widens the scan and link/remove/dedupe mutate files outside
// FCLONES_SCAN_PATHS. A word passes only as the value of an option opts marks
// as taking one (operandOptions; helpCmd lists them), so an option the table
// lacks is refused too, its arity unknown. "--" is refused anywhere, since clap
// reads every token after it as a scan path, and so is a value-taking option
// as the last word, as clap refuses it.
func rejectPositionalArgs(raw, envVar string, opts map[string]bool, helpCmd string) error {
	parsed, err := parseArgString(raw, envVar)
	if err != nil {
		return err
	}
	wantOperand := false
	for i, arg := range parsed {
		// Every refusal names the token by position, never by its text, which
		// is the operator's.
		switch {
		case arg == "--":
			slog.Error("end-of-options marker not allowed",
				"position", i+1, "env", envVar,
				"remedy", "remove it; put folders to scan in FCLONES_SCAN_PATHS", logKeyOutcome, "config_error")
			return fmt.Errorf("argument %d of %s is --, which is not allowed (fclones reads every word after it as a scan path; put folders to scan in FCLONES_SCAN_PATHS)", i+1, envVar)
		case wantOperand:
			wantOperand = false
		case len(arg) > 1 && arg[0] == '-':
			known, operand := optionOperand(arg, opts)
			if !known {
				slog.Error("unknown fclones option",
					"position", i+1, "env", envVar,
					"remedy", "use an option listed by "+helpCmd, logKeyOutcome, "config_error")
				return fmt.Errorf("argument %d of %s is not an option the pinned fclones accepts there (use an option listed by %s)", i+1, envVar, helpCmd)
			}
			wantOperand = operand
		default:
			slog.Error("positional argument not allowed",
				"position", i+1, "env", envVar, "remedy", positionalRemedy, logKeyOutcome, "config_error")
			return fmt.Errorf("argument %d of %s: positional argument not allowed (fclones reads it as an extra scan path; %s)", i+1, envVar, positionalRemedy)
		}
	}
	if wantOperand {
		slog.Error("option is missing its value",
			"position", len(parsed), "env", envVar,
			"remedy", "give the value after it, or attach it with =", logKeyOutcome, "config_error")
		return fmt.Errorf("argument %d of %s needs a value after it (give the value after it, or attach it with =)", len(parsed), envVar)
	}
	return nil
}

// optionOperand reads one option token as clap does: "--long" or
// "--long=value", or a cluster of short flags such as "-.L" in which the
// first value-taking flag takes the rest of the token ("-d3", "-d=3") as its
// value. It reports whether every flag is in opts and whether the token
// leaves its value to the next word.
func optionOperand(arg string, opts map[string]bool) (known, operand bool) {
	if long, attached := strings.CutPrefix(arg, "--"); attached {
		name, _, hasValue := strings.Cut(long, "=")
		takesValue, ok := opts["--"+name]
		return ok, takesValue && !hasValue
	}
	cluster := arg[1:]
	for i, r := range cluster {
		takesValue, ok := opts["-"+string(r)]
		if !ok {
			return false, false
		}
		if takesValue {
			return true, i+utf8.RuneLen(r) == len(cluster)
		}
	}
	return true, false
}

// parseArgString splits a shell-style env value into tokens, logging and
// wrapping any syntax error with the env var name so every caller surfaces
// an identical "invalid argument syntax in <ENV>" message.
func parseArgString(raw, envVar string) ([]string, error) {
	parsed, err := args.Parse(raw)
	if err != nil {
		attrs := []any{"env", envVar, "remedy", syntaxRemedy, logKeyOutcome, "config_error", "error", err}
		if se, ok := errors.AsType[*args.SyntaxError](err); ok {
			attrs = append(attrs, "byte", se.Byte)
		}
		slog.Error("invalid argument syntax", attrs...)
		return nil, fmt.Errorf("invalid argument syntax in %s: %w (%s)", envVar, err, syntaxRemedy)
	}
	return parsed, nil
}

// syntaxRemedy is what to do about either fault args.Parse reports.
const syntaxRemedy = "close the quote, or escape a literal quote or a trailing backslash with a backslash"

// dangerousRemedy is what to do about a refused dangerous flag.
const dangerousRemedy = "remove it, or set ALLOW_UNSAFE_ARGS=true to allow --transform, --in-place and --no-copy"

// rejectDangerousArgs blocks fclones flags that could execute arbitrary commands.
func rejectDangerousArgs(raw, envVar string) error {
	parsed, err := parseArgString(raw, envVar)
	if err != nil {
		return err
	}
	for i, arg := range parsed {
		lower := strings.ToLower(arg)
		for _, flag := range dangerousFlags {
			if lower == flag || strings.HasPrefix(lower, flag+"=") {
				slog.Error("dangerous flag not allowed", "flag", flag, "position", i+1, "env", envVar,
					"remedy", dangerousRemedy, logKeyOutcome, "config_error")
				return fmt.Errorf("dangerous flag %s not allowed in %s at argument %d (%s)", flag, envVar, i+1, dangerousRemedy)
			}
		}
	}
	return nil
}

// verifyCacheDir checks the cache volume as verifyDir does.
func verifyCacheDir(ctx context.Context) error {
	if err := verifyDir(ctx, cacheDir, 10*time.Second); err != nil {
		return fmt.Errorf("verify cache dir: %w", err)
	}
	slog.Debug("cache directory verified", "path", cacheDir)
	return nil
}

// cacheReachWideMsg is the start warning for a cache folder others can reach.
const cacheReachWideMsg = "cache.folder.reach_wide"

// verifyDir runs writeProbe on dir, bounded by timeout so a hung filesystem
// cannot block startup, and passes its reach to warnCacheReach.
func verifyDir(ctx context.Context, dir string, timeout time.Duration) error {
	reach, err := verifyDirWithProbe(ctx, dir, timeout, writeProbe)
	if err != nil {
		return err
	}
	warnCacheReach(reach)
	return nil
}

// warnCacheReach logs one warning when principals besides the cache folder's
// owner can reach it, or when filesafe could not show who can, rendering the
// reach as filesafe words it and never the path. Who may reach the folder is
// the operator's call, set by the host folder's mode and access list, so the
// start goes on.
func warnCacheReach(reach *filesafe.Reach) {
	if reach != nil {
		slog.Warn(cacheReachWideMsg, "reach", reach.String())
	}
}

// writeProbe proves dir is a directory the process's user owns and returns
// who else can reach it: nil for the owner alone, else the principals, or a
// reach filesafe could not show. A missing dir, a symlink, another kind of file and a folder
// another user owns are refused, since whoever owns a folder can swap what
// it holds. It then confirms a byte can be written and flushed inside dir,
// so a full or over-quota dir fails here. The probe file is filesafe's own
// exclusive create, so a file or symlink already in dir is never opened,
// truncated or removed. No error names a path.
func writeProbe(ctx context.Context, dir string) (*filesafe.Reach, error) {
	reach, err := filesafe.CheckDataDir(dir)
	if err != nil {
		return nil, err
	}
	res, err := filesafe.ProbeWritable(ctx, dir)
	if err != nil {
		return nil, err
	}
	if !res.Writable() {
		return nil, res.Err
	}
	return reach, nil
}

// verifyDirWithProbe runs probe(dir) in a goroutine and returns its result,
// or verifyStopped's error if timeout elapses or ctx is cancelled first; a ctx
// already done starts no probe. probe is a parameter so tests can inject a
// blocking probe to exercise both branches deterministically.
func verifyDirWithProbe(ctx context.Context, dir string, timeout time.Duration, probe func(context.Context, string) (*filesafe.Reach, error)) (*filesafe.Reach, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, verifyStopped(err, timeout)
	}

	type result struct {
		reach *filesafe.Reach
		err   error
	}
	done := make(chan result, 1)
	go func() {
		reach, err := probe(ctx, dir)
		done <- result{reach, err}
	}()
	select {
	case r := <-done:
		return r.reach, r.err
	case <-ctx.Done():
		return nil, verifyStopped(ctx.Err(), timeout)
	}
}

// verifyStopped is the error for a check that timeout or a cancellation
// ended, wrapping the context's error so errors.Is tells the two apart.
func verifyStopped(err error, timeout time.Duration) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("verification timed out after %s: %w", timeout, err)
	}
	return fmt.Errorf("verification stopped: %w", err)
}
