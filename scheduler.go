package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/docker-fclones-scheduler/internal/args"
	"github.com/cplieger/docker-fclones-scheduler/internal/capbuf"
	"github.com/cplieger/docker-fclones-scheduler/internal/linefilter"
	"github.com/cplieger/docker-fclones-scheduler/internal/parsing"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/scheduler/v3"
)

var defaultCommandRunner = scheduler.NewCommandRunner(scheduler.DefaultGrace)

// reportTempPattern is the os.CreateTemp pattern for the per-scan report under
// /cache. cleanStaleReports globs the identical pattern to reclaim orphans, so
// the two must stay in lockstep.
const reportTempPattern = "fclones_report_*.txt"

// logKeyDurationS tags an integer-seconds phase duration; omitted on the
// interrupted-shutdown line since an interrupted phase has no meaningful
// duration.
const logKeyDurationS = "duration_s"

// logKeyOutcome tags the terminal outcome of a run or startup, so one log
// query (outcome=~".+") finds every outcome. Run-once logs shutdown and
// skipped again at WARN, where the daemon's are INFO: a one-shot run that did
// not run is a failed batch job to its reader.
const logKeyOutcome = "outcome"

// cleanStaleReports removes orphaned fclones report temp files left in /cache
// by a previous scan whose `defer os.Remove` never ran (SIGKILL after grace,
// OOM, power loss). Takes the same advisory flock scans use before sweeping,
// so it never unlinks a report owned by a concurrent scan in any process.
func cleanStaleReports() {
	lock, ok, lockErr := scheduler.TryLock(scanLockPath)
	if lockErr != nil {
		slog.Warn("cannot acquire scan lock for stale-report sweep, skipping; orphaned report temp files (if any) may remain",
			"path", scanLockPath, "error", lockErr)
		return
	}
	if !ok {
		slog.Debug("scan in flight, skipping stale-report sweep")
		return
	}
	defer lock.Unlock()

	sweepStaleReports(reportDir)
}

// sweepStaleReports removes report temp files matching reportTempPattern in
// dir. Callers must already hold the scan lock: it does no locking itself and
// would otherwise race a live scan's report file.
func sweepStaleReports(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, reportTempPattern))
	if err != nil {
		return
	}
	for _, m := range matches {
		if rmErr := os.Remove(m); rmErr != nil {
			slog.Warn("failed to remove stale report temp file", "path", m, "error", rmErr)
			continue
		}
		slog.Debug("removed stale report temp file", "path", m)
	}
}

// --- Scan Job ---

// newScanID returns a short random hex token that ties together the log lines
// of one run.
func newScanID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(b[:])
}

// markerAction decides runFclonesJob's deferred health-marker update. When
// the parent context was cancelled (ctxErr != nil) the run was interrupted
// rather than completed, so set is false and the marker is left untouched.
// A process group that survived its SIGKILL is a fault even during a stop,
// so it records a failed run. Otherwise set is true and healthy reports
// whether the run succeeded.
func markerAction(ctxErr, runErr error) (set, healthy bool) {
	if errors.Is(runErr, scheduler.ErrGroupSurvived) {
		return true, false
	}
	if ctxErr != nil {
		return false, false
	}
	return true, runErr == nil
}

// streamAttrs returns the captured-output slog attributes shared by the
// timeout and exec-error outcomes: the stderr trio plus the stdout trio when
// stdout was captured (the scan phase streams stdout to the report file and
// passes nil).
func streamAttrs(stderr, stdout *capbuf.Buffer) []any {
	// The captured tails hold attacker-named scanned paths (CWE-117).
	attrs := []any{
		"stderr", textsafe.Sanitize(stderr.String()),
		"stderr_total_bytes", stderr.Total(),
		"stderr_truncated", stderr.Truncated(),
	}
	if stdout != nil {
		attrs = append(attrs,
			"stdout", textsafe.Sanitize(stdout.String()),
			"stdout_total_bytes", stdout.Total(),
			"stdout_truncated", stdout.Truncated())
	}
	return attrs
}

// classifyAndLogOutcome classifies a finished subprocess run and logs any
// terminal (non-success) outcome, returning the outcome, done (true for
// every outcome except outcomeSuccess), and the error the phase should
// return (nil for an expected shutdown). Keeps the scan and action phases'
// log keys, return semantics, and truncation attrs from drifting apart. The
// action phase passes its stdout buffer (the scan passes nil) and any
// phase-specific attrs via extra.
func classifyAndLogOutcome(
	parent context.Context,
	log *slog.Logger,
	phase string,
	runErr error,
	timeout, duration time.Duration,
	stderr, stdout *capbuf.Buffer,
	extra ...any,
) (outcome phaseOutcome, done bool, err error) {
	switch outcome = classifyExecOutcome(runErr); outcome {
	case outcomeSuccess:
		return outcome, false, nil
	case outcomeShutdown:
		attrs := make([]any, 0, 6+len(extra))
		attrs = append(attrs,
			logKeyOutcome, outcome,
			"cause", context.Cause(parent),
		)
		attrs = append(attrs, extra...)
		log.Info(phase+" interrupted", attrs...)
		return outcome, true, nil
	case outcomeTimeout:
		// 10 fixed attrs + up to 12 from streamAttrs (stderr trio +
		// optional stdout trio) + caller extra; never under-allocates.
		attrs := make([]any, 0, 22+len(extra))
		attrs = append(attrs,
			logKeyOutcome, outcome,
			"timeout", timeout, "duration", duration,
			logKeyDurationS, int(duration.Round(time.Second).Seconds()),
		)
		attrs = append(attrs, streamAttrs(stderr, stdout)...)
		attrs = append(attrs, extra...)
		log.Error(phase+" timeout exceeded", attrs...)
		return outcome, true, fmt.Errorf("%s timeout exceeded after %s", phase, timeout)
	case outcomeExecError:
		// 10 fixed attrs + up to 12 from streamAttrs (stderr trio +
		// optional stdout trio) + caller extra; never under-allocates.
		attrs := make([]any, 0, 22+len(extra))
		attrs = append(attrs,
			logKeyOutcome, outcome,
			"duration", duration,
			logKeyDurationS, int(duration.Round(time.Second).Seconds()),
			"error", runErr,
		)
		attrs = append(attrs, streamAttrs(stderr, stdout)...)
		attrs = append(attrs, extra...)
		log.Error(phase+" failed", attrs...)
		return outcome, true, fmt.Errorf("%s exec failed: %w", phase, runErr)
	default:
		panic(fmt.Sprintf("unhandled phaseOutcome: %d", int(outcome)))
	}
}

// Where runFclonesJob and the start-up sweep take the scan lock and find the
// reports; package vars so a test can run them outside the container.
var (
	scanLockPath = lockFile
	reportDir    = cacheDir
)

// runFclonesJob attempts one scan+action and reports how it ended. ran is
// false ONLY when the scan lock was already held by another process (a
// different container or a manual `docker run` sharing this /cache; the
// daemon owns all in-process runs): no scan or action ran. err is non-nil on a
// genuine failure and nil on the lock skip, a clean run and a shutdown. The
// caller hands the report to reporter.report. watch shows each phase while it runs.
func runFclonesJob(ctx context.Context, cfg *config, trigger string, newCmd scheduler.CommandRunner, watch phaseWatch) jobReport {
	rep := jobReport{scanID: newScanID(), trigger: trigger, ran: true}
	lock, ok, lockErr := scheduler.TryLock(scanLockPath)
	if lockErr != nil {
		slog.Error("cannot acquire scan lock", "trigger", trigger, logKeyOutcome, "lock_error", "path", scanLockPath, "error", lockErr)
		return rep.ended(resultLockError, lockErr)
	}
	if !ok {
		slog.Info("job already running elsewhere, skipping overlapping request", "trigger", trigger, logKeyOutcome, "skipped")
		return jobReport{trigger: trigger}
	}
	defer lock.Unlock()

	log := slog.With("scan_id", rep.scanID, "trigger", trigger)

	scanArgs, err := buildScanArgs(cfg)
	if err != nil {
		log.Error("scan failed to start", "reason", "bad_args", logKeyOutcome, "start_error", "error", err)
		return rep.ended(resultStartError, err)
	}

	tmpFile, err := os.CreateTemp(reportDir, reportTempPattern)
	if err != nil {
		log.Error("scan failed to start", "reason", "tmpfile", logKeyOutcome, "start_error", "error", err)
		return rep.ended(resultStartError, err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	log.Info("scan starting",
		"target", cfg.ScanPath,
		"binary", "fclones", "args", scanArgs,
		"timeout", cfg.PhaseTimeout)

	scanCtx, cancel := phaseContext(ctx, cfg.PhaseTimeout)
	defer cancel()

	errBuf := &capbuf.Buffer{Max: streamCapBytes}
	scanFilter := linefilter.New(os.Stderr)
	cmd := newCmd(scanCtx, "fclones", scanArgs...)
	cmd.Stdout = tmpFile
	cmd.Stderr = io.MultiWriter(scanFilter, errBuf)

	startTime := time.Now()
	over := watch.begin(log, phaseScan)
	runErr := cmd.Run()
	over()
	duration := time.Since(startTime)
	rep.scanRan, rep.scanDuration = true, duration
	scanFilter.Flush()
	if n := scanFilter.Floods(); n > 0 {
		log.Warn("fclones emitted a no-newline output flood; partial line force-flushed at cap",
			"flood_count", n, "cap_bytes", linefilter.MaxLineBytes)
	}
	if cerr := tmpFile.Close(); cerr != nil {
		log.Warn("failed to close report temp file", "error", cerr)
	}

	if outcome, done, phaseErr := classifyAndLogOutcome(ctx, log, phaseScan, runErr,
		cfg.PhaseTimeout, duration, errBuf, nil); done {
		return rep.ended(runResult(outcome.String()), phaseErr)
	}
	// success: continue to report parsing

	reportFile, err := os.Open(tmpPath)
	if err != nil {
		log.Error("failed to open report for decode",
			logKeyOutcome, "decode_error", "error", err)
		return rep.ended(resultDecodeError, err)
	}
	report, decErr := parsing.DecodeReport(bufio.NewReaderSize(reportFile, 64*1024), maxLoggedGroups)
	if cerr := reportFile.Close(); cerr != nil {
		log.Warn("failed to close report file after decode", "error", cerr)
	}
	if decErr != nil {
		// A successful scan with an undecodable report means upstream format
		// drift, an interrupted write, or corruption — fail loudly rather than
		// risk silently degraded stats.
		log.Error("fclones report decode failed; failing the run",
			logKeyOutcome, "decode_error", "error", decErr)
		return rep.ended(resultDecodeError, fmt.Errorf("decode fclones report: %w", decErr))
	}
	rep.scan = &scanTotals{
		groups:         report.TotalGroups,
		duplicateFiles: report.TotalDuplicates,
		redundantBytes: report.Stats.RedundantFileSize,
	}

	hasDuplicates := report.TotalGroups > 0

	log.Info("scan complete",
		logKeyDurationS, int(duration.Round(time.Second).Seconds()),
		"redundant_human", parsing.HumanBytes(report.Stats.RedundantFileSize),
		"groups", report.TotalGroups,
		"duplicate_files", report.TotalDuplicates,
		"duplicates_found", hasDuplicates)

	if hasDuplicates {
		logDuplicateGroups(log, &report)
	}

	if !shouldRunAction(log, cfg, hasDuplicates) {
		return rep.ended(resultSuccess, nil)
	}

	act, err := runFclonesAction(ctx, cfg, tmpPath, &report, log, newCmd, watch)
	rep.action = &act
	return rep.ended(act.result, err)
}

// shouldRunAction reports whether the action phase should run after a scan.
// Report-only mode never runs an action; otherwise it runs exactly when the
// report carries duplicate groups (the decode is strict, so a zero here is
// a genuine zero).
func shouldRunAction(log *slog.Logger, cfg *config, hasDuplicates bool) bool {
	if cfg.Action == actionGroup {
		return false
	}
	if !hasDuplicates {
		log.Info("action skipped",
			"action", cfg.Action, "reason", "no_duplicates")
		return false
	}
	return true
}

// Duplicate-detail log caps. maxLoggedGroups also bounds how many decoded
// groups DecodeReport retains in memory (the streamed totals cover the
// rest).
const (
	maxLoggedGroups = 100
	maxLoggedPairs  = 500
)

// logDuplicateGroups emits one `duplicate file` line per (keeper, duplicate)
// pair from the report's retained groups, bounded by the pair and byte caps;
// the truncation line reports full-document totals from the streamed
// counts.
func logDuplicateGroups(log *slog.Logger, report *parsing.Report) {
	pairsEmitted := 0
	detailBytes := 0

pairs:
	for i, g := range report.Groups {
		for _, dup := range g.Duplicates {
			if pairsEmitted >= maxLoggedPairs {
				break pairs
			}
			detailBytes += len(g.Keeper) + len(dup)
			if detailBytes > logDetailCapBytes {
				log.Info("duplicate detail truncated, byte cap reached",
					"logged_pairs", pairsEmitted,
					"cap_bytes", logDetailCapBytes)
				break pairs
			}
			log.Info("duplicate file",
				"group", i+1,
				"keeper", textsafe.Sanitize(g.Keeper),
				"duplicate", textsafe.Sanitize(dup),
				"size", g.SizePerDup)
			pairsEmitted++
		}
	}

	if pairsEmitted < report.TotalDuplicates {
		log.Info("duplicate pairs truncated",
			"logged_pairs", pairsEmitted,
			"total_pairs", report.TotalDuplicates,
			"logged_groups", len(report.Groups),
			"total_groups", report.TotalGroups)
	}
}

// buildScanArgs constructs the fclones scan command arguments from config.
func buildScanArgs(cfg *config) ([]string, error) {
	cmdArgs := []string{string(actionGroup)}
	scanArgs, err := args.Parse(cfg.ScanPath)
	if err != nil {
		return nil, fmt.Errorf("invalid scan path syntax: %w", err)
	}
	cmdArgs = append(cmdArgs, scanArgs...)

	if cfg.Args != "" {
		extraArgs, err := args.Parse(cfg.Args)
		if err != nil {
			return nil, fmt.Errorf("invalid FCLONES_ARGS syntax: %w", err)
		}
		cmdArgs = append(cmdArgs, extraArgs...)
	}

	// Wrapper-owned flags: --cache shares the fclones hash cache across runs,
	// and -f json is the report contract DecodeReport is built against. Both
	// are rejected in FCLONES_ARGS at startup, so user args can never fight
	// them.
	cmdArgs = append(cmdArgs, "--cache", "-f", "json")
	return cmdArgs, nil
}

// --- Action ---

// buildActionArgs constructs the fclones action command arguments from config.
func buildActionArgs(cfg *config) ([]string, error) {
	if cfg.Action == actionGroup {
		return nil, nil
	}

	cmdArgs := []string{string(cfg.Action)}
	if cfg.ActionArgs != "" {
		extraArgs, err := args.Parse(cfg.ActionArgs)
		if err != nil {
			return nil, fmt.Errorf("invalid FCLONES_ACTION_ARGS syntax: %w", err)
		}
		cmdArgs = append(cmdArgs, extraArgs...)
	}
	return cmdArgs, nil
}

// phaseContext derives the per-phase context from the configured timeout. A
// non-positive timeout (SCAN_TIMEOUT=0) means no deadline, but the phase
// still runs under the parent ctx so SIGTERM cancels it. The caller must
// defer the returned cancel.
func phaseContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

// resolveActionSummary parses the action phase's captured streams into an
// ActionSummary, preferring a recognized stderr summary (where fclones
// prints it) and falling back to stdout. A matched stdout summary wins over
// an unmatched stderr fallback line. When neither stream has a recognizable
// summary but output exists, it warns "possible fclones format drift":
// without this, an upstream wording change silently zeroes the
// files_deduped/bytes_reclaimed fields while the run stays healthy.
func resolveActionSummary(log *slog.Logger, act action, stderrOut, stdoutOut string) parsing.ActionSummary {
	summary := parsing.ParseActionSummary(stderrOut)
	if !summary.Matched {
		if alt := parsing.ParseActionSummary(stdoutOut); alt.Matched || summary.RawLine == "" {
			summary = alt
		}
	}
	if !summaryRecognized(summary) {
		log.Warn("action summary not recognized, possible fclones format drift",
			"action", act, "result", textsafe.Sanitize(summary.RawLine))
	}
	return summary
}

// actionAccomplishedNothing reports whether a finished mutating action left
// every duplicate in place. The scan found duplicates, so a RECOGNIZED summary
// of zero processed files means fclones exited 0 having done nothing, as a
// write permission problem in the scan tree does: fclones only warns when it
// cannot open a duplicate for write. An unrecognized summary, a `--dry-run`
// action's "Would process N files" included (fclones v0.35.0), proves nothing
// and stays with resolveActionSummary's drift warning.
func actionAccomplishedNothing(summary parsing.ActionSummary) bool {
	return summary.Matched && summary.Files == 0
}

// everyGroupLostAFile reports whether each group of the scan has a file that is
// gone now. fclones v0.35.0 then leaves the whole group alone, so nothing was left
// to do. Groups past the retained ones are not proven, and neither is a file that
// cannot be looked at, nor one whose name fclones escaped with a backslash.
func everyGroupLostAFile(report *parsing.Report) bool {
	if report.TotalGroups == 0 || len(report.Groups) != report.TotalGroups {
		return false
	}
	gone := func(path string) bool {
		_, err := os.Stat(path) // follows a link, as fclones does
		return errors.Is(err, fs.ErrNotExist) && !strings.Contains(path, `\`)
	}
	for _, g := range report.Groups {
		if !gone(g.Keeper) && !slices.ContainsFunc(g.Duplicates, gone) {
			return false
		}
	}
	return true
}

// judgeNothingDone tells a run whose files have moved since the scan, which is a
// good one, from an action that failed on every duplicate.
func judgeNothingDone(log *slog.Logger, act action, summary parsing.ActionSummary, report *parsing.Report, duration time.Duration) (runResult, error) {
	if everyGroupLostAFile(report) {
		log.Info("files moved since the scan, nothing left to do", "action", act, "groups", report.TotalGroups)
		return resultSuccess, nil
	}
	// fclones exits 0 after failing every operation it attempted, so
	// nothing else can fail this run: without this the container reports
	// healthy while reclaiming nothing on every pass.
	log.Error("action reclaimed nothing; failing the run",
		logKeyOutcome, "action_no_op",
		"action", act,
		logKeyDurationS, int(duration.Round(time.Second).Seconds()),
		"files_deduped", summary.Files,
		"bytes_reclaimed", summary.ReclaimedBytes,
		"result", textsafe.Sanitize(summary.RawLine))
	return resultActionNoOp, fmt.Errorf("%s action reclaimed nothing over the duplicates the scan found: %s",
		act, textsafe.SanitizeSingleLine(summary.RawLine))
}

// runFclonesAction executes the post-scan action (remove, link, dedupe) on
// the report file. It returns a nil error on success (including the
// group-only case with no action to run, and shutdown mid-action) and a
// non-nil one when the action cannot start, times out, exits non-zero, or
// completes having deduped nothing; act.result names which.
func runFclonesAction(ctx context.Context, cfg *config, reportPath string, report *parsing.Report, log *slog.Logger, newCmd scheduler.CommandRunner, watch phaseWatch) (act actionRun, err error) {
	act.result = resultSuccess
	actionCmdArgs, err := buildActionArgs(cfg)
	if err != nil {
		log.Error("invalid FCLONES_ACTION_ARGS syntax", logKeyOutcome, "start_error", "error", err)
		act.result = resultStartError
		return act, err
	}
	if actionCmdArgs == nil {
		return act, nil
	}

	if ctx.Err() != nil {
		event, cause := "action skipped, shutting down", context.Cause(ctx)
		if errors.Is(cause, errStoppedByHand) {
			event = "action skipped, stopped by hand"
		}
		log.Info(event, logKeyOutcome, outcomeShutdown, "cause", cause)
		return act, nil
	}

	actionCtx, cancel := phaseContext(ctx, cfg.PhaseTimeout)
	defer cancel()

	log.Info("performing action",
		"binary", "fclones", "args", actionCmdArgs,
		"report", reportPath)

	inFile, err := os.Open(reportPath)
	if err != nil {
		log.Error("failed to open report for action", logKeyOutcome, "start_error", "error", err)
		act.result = resultStartError
		return act, err
	}
	defer inFile.Close()

	actionStdout := &capbuf.Buffer{Max: streamCapBytes}
	actionStderr := &capbuf.Buffer{Max: streamCapBytes}
	actionFilter := linefilter.New(os.Stderr)
	actionCmd := newCmd(actionCtx, "fclones", actionCmdArgs...)
	actionCmd.Stdin = inFile
	actionCmd.Stdout = actionStdout
	actionCmd.Stderr = io.MultiWriter(actionFilter, actionStderr)

	startTime := time.Now()
	over := watch.begin(log, phaseAction)
	runErr := actionCmd.Run()
	over()
	duration := time.Since(startTime)
	act.ran, act.duration = true, duration
	actionFilter.Flush()
	if n := actionFilter.Floods(); n > 0 {
		log.Warn("fclones emitted a no-newline output flood; partial line force-flushed at cap",
			"flood_count", n, "cap_bytes", linefilter.MaxLineBytes)
	}
	if outcome, done, phaseErr := classifyAndLogOutcome(ctx, log, phaseAction, runErr,
		cfg.PhaseTimeout, duration, actionStderr, actionStdout, "action", cfg.Action); done {
		act.result = runResult(outcome.String())
		return act, phaseErr
	}
	// success: continue to summary parsing

	summary := resolveActionSummary(log, cfg.Action, actionStderr.String(), actionStdout.String())
	act.summary, act.summarized = summary, true

	if actionStdout.Truncated() || actionStderr.Truncated() {
		log.Warn("action output exceeded capture cap; summary stats may be incomplete",
			"action", cfg.Action,
			"stdout_total_bytes", actionStdout.Total(),
			"stdout_truncated", actionStdout.Truncated(),
			"stderr_total_bytes", actionStderr.Total(),
			"stderr_truncated", actionStderr.Truncated(),
			"cap_bytes", streamCapBytes)
	}

	if actionAccomplishedNothing(summary) {
		act.result, err = judgeNothingDone(log, cfg.Action, summary, report, duration)
		return act, err
	}

	attrs := []any{
		"action", cfg.Action,
		logKeyDurationS, int(duration.Round(time.Second).Seconds()),
		"files_deduped", summary.Files,
		"bytes_reclaimed", summary.ReclaimedBytes,
		"reclaimed_human", parsing.HumanBytes(summary.ReclaimedBytes),
	}
	if summary.Estimated {
		// dedupe reports an advisory upper bound ("reclaimed up to X").
		attrs = append(attrs, "reclaimed_estimated", true)
	}
	if summary.Files == 0 && summary.ReclaimedBytes == 0 && summary.RawLine != "" {
		attrs = append(attrs, "result", textsafe.Sanitize(summary.RawLine))
	}
	log.Info("action complete", attrs...)
	return act, nil
}
