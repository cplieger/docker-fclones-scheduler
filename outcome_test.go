package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/cplieger/go/scheduler/v3"
)

func TestClassifyExecOutcome(t *testing.T) {
	t.Parallel()

	exitErr := errors.New("signal: terminated")
	tests := []struct {
		runErr error
		name   string
		want   phaseOutcome
	}{
		{name: "nil error returns success", runErr: nil, want: outcomeSuccess},
		{name: "deadline joined to the exit returns timeout", runErr: fmt.Errorf("%w: %w", context.DeadlineExceeded, exitErr), want: outcomeTimeout},
		{name: "deadline alone returns timeout", runErr: context.DeadlineExceeded, want: outcomeTimeout},
		{name: "cancel joined to the exit returns shutdown", runErr: fmt.Errorf("%w: %w", context.Canceled, exitErr), want: outcomeShutdown},
		{name: "generic exec error returns exec_error", runErr: errors.New("exit status 1"), want: outcomeExecError},
		{name: "survived group after a clean exit returns exec_error", runErr: scheduler.ErrGroupSurvived, want: outcomeExecError},
		{name: "survived group outranks a timeout", runErr: fmt.Errorf("%w: %w", scheduler.ErrGroupSurvived, context.DeadlineExceeded), want: outcomeExecError},
		{name: "survived group outranks a shutdown", runErr: fmt.Errorf("%w: %w", scheduler.ErrGroupSurvived, context.Canceled), want: outcomeExecError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := classifyExecOutcome(tt.runErr); got != tt.want {
				t.Errorf("classifyExecOutcome(%v) = %v, want %v", tt.runErr, got, tt.want)
			}
		})
	}
}

// TestPhaseOutcomesAreRunResults pins that each outcome that ends a run names a
// declared run result: scheduler.go converts one into the other by its name, and
// recording an undeclared result panics.
func TestPhaseOutcomesAreRunResults(t *testing.T) {
	t.Parallel()
	for _, o := range []phaseOutcome{outcomeTimeout, outcomeExecError} {
		if r := runResult(o.String()); !slices.Contains(runResults, r) {
			t.Errorf("phase outcome %v converts to run result %q, which runResults does not declare", o, r)
		}
	}
}

func TestPhaseOutcomeString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		want    string
		outcome phaseOutcome
	}{
		{"success", outcomeSuccess},
		{"timeout", outcomeTimeout},
		{"shutdown", outcomeShutdown},
		{"exec_error", outcomeExecError},
	}
	for _, tt := range tests {
		if got := tt.outcome.String(); got != tt.want {
			t.Errorf("phaseOutcome(%d).String() = %q, want %q", int(tt.outcome), got, tt.want)
		}
	}
}

func TestPhaseOutcomeStringPanicsOnUnknown(t *testing.T) {
	t.Parallel()
	defer func() {
		if r := recover(); r == nil {
			t.Error("phaseOutcome(99).String(): expected panic on unhandled value, got none")
		}
	}()
	_ = phaseOutcome(99).String()
}

func TestClassifyRunOnceOutcome(t *testing.T) {
	t.Parallel()
	errBoom := errors.New("boom")
	tests := []struct {
		runErr error
		ctxErr error
		name   string
		want   runOnceOutcome
		ran    bool
	}{
		{nil, nil, "completed clean scan is OK", runOnceOK, true},
		{errBoom, nil, "exec error or timeout is failed", runOnceFailed, true},
		{nil, nil, "lock-held skip is skipped", runOnceSkipped, false},
		{nil, context.Canceled, "interrupt after a started scan is interrupted", runOnceInterrupted, true},
		{errBoom, context.Canceled, "a real error outranks a concurrent interrupt", runOnceFailed, true},
		{errBoom, nil, "a real error outranks a lock skip", runOnceFailed, false},
		{nil, context.Canceled, "a lock skip outranks an interrupt", runOnceSkipped, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := classifyRunOnceOutcome(tt.ran, tt.runErr, tt.ctxErr); got != tt.want {
				t.Errorf("classifyRunOnceOutcome(ran=%v, runErr=%v, ctxErr=%v) = %d, want %d",
					tt.ran, tt.runErr, tt.ctxErr, got, tt.want)
			}
		})
	}
}
