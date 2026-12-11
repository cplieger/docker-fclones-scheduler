package main

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
)

var stallSecondsRe = regexp.MustCompile(`>\s*(\d+)`)

// ruleExprs returns each alert of a shipped rule file with its expression.
func ruleExprs(t *testing.T, path string) map[string]string {
	t.Helper()
	rules := make(map[string]string)
	for _, r := range alertrules.Load(t, path) {
		rules[r.Alert] = strings.TrimSpace(r.Expr)
	}
	return rules
}

// noticeRules returns the rules in path labelled severity: info.
func noticeRules(t *testing.T, path string) map[string]bool {
	t.Helper()
	notices := make(map[string]bool)
	for _, r := range alertrules.Load(t, path) {
		if r.Labels["severity"] == "info" {
			notices[r.Alert] = true
		}
	}
	return notices
}

// TestPromQLRulesReadTheServedPage checks the PromQL rules against the
// registry serve builds.
func TestPromQLRulesReadTheServedPage(t *testing.T) {
	alertrules.CheckPromQL(t, "alerts", alertrules.PromQL{
		Build: func(testing.TB, alertrules.ConditionRead) *measure.Registry {
			reg, _ := newReporter(&config{}, health.NewStatus())
			return reg
		},
		Released: map[string]string{
			"FclonesDown":           "",
			"FclonesRunFailed":      "",
			"FclonesScanStalled":    "",
			"FclonesFormatDrift":    "",
			"FclonesSpaceReclaimed": "",
		},
	})
}

// TestPromQLRulesReadSeededFamilies fails when a family has no sample before
// the first run, so a rule over it would see nothing, or when a PromQL rule
// names no family the registry serves.
func TestPromQLRulesReadSeededFamilies(t *testing.T) {
	reg, _ := newReporter(&config{}, health.NewStatus())
	families, err := reg.Gather(t.Context())
	if err != nil {
		t.Fatalf("Gather = %v", err)
	}
	served := []string{"up"}
	for _, f := range families {
		if len(f.Samples) == 0 {
			t.Errorf("%s has no sample before the first run, so a rule over it sees nothing", f.Name)
		}
		served = append(served, f.Name)
	}
	for alert, expr := range ruleExprs(t, promqlRules) {
		reads := slices.ContainsFunc(served, func(name string) bool {
			return regexp.MustCompile(`\b` + name + `\b`).MatchString(expr)
		})
		if !reads {
			t.Errorf("%s reads no series the registry serves: %s", alert, expr)
		}
	}
}

// oneSided names the alerts that exist in one rule file only, with the alert
// that covers the same problem in the other file.
var oneSided = map[string]string{
	"FclonesDown": "FclonesScanStalled",
}

// TestHeadersNameTheOneSidedAlerts keeps each one-sided alert and its cover in
// both file headers, where a user deciding which file to load reads them.
func TestHeadersNameTheOneSidedAlerts(t *testing.T) {
	for _, path := range []string{promqlRules, logqlRules} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		header, _, _ := strings.Cut(string(raw), "groups:")
		for alert, cover := range oneSided {
			if !strings.Contains(header, alert) || !strings.Contains(header, cover) {
				t.Errorf("%s header does not name %s and its cover %s", path, alert, cover)
			}
		}
	}
}

// TestPromQLStallWindowEqualsTheHealthDeadline keeps the metric stall rule at
// the healthcheck's deadline at the default settings, as the log rule is.
func TestPromQLStallWindowEqualsTheHealthDeadline(t *testing.T) {
	deadline := health.Lease{Interval: defaultInterval, Cycles: 2, Timeout: defaultScanTimeout, Attempts: 2}.Duration()
	expr, ok := ruleExprs(t, promqlRules)["FclonesScanStalled"]
	if !ok {
		t.Fatal("alerts/promql.yaml has no FclonesScanStalled rule")
	}
	matches := stallSecondsRe.FindAllStringSubmatch(expr, -1)
	if len(matches) == 0 {
		t.Fatalf("FclonesScanStalled compares no age in seconds: %s", expr)
	}
	for _, m := range matches {
		seconds, _ := strconv.Atoi(m[1])
		if seconds == 0 {
			continue
		}
		if got := time.Duration(seconds) * time.Second; got != deadline {
			t.Errorf("FclonesScanStalled waits %s, want the healthcheck's %s", got, deadline)
		}
	}
}
