package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/cplieger/go/scheduler/v3"
)

// phaseOutcome classifies the result of a subprocess execution phase.
type phaseOutcome int

var _ fmt.Stringer = phaseOutcome(0)

const (
	outcomeSuccess   phaseOutcome = iota
	outcomeTimeout                // the phase deadline stopped the child
	outcomeShutdown               // SIGTERM/SIGINT stopped the child
	outcomeExecError              // the child failed, or its process group outlived its stop
)

func (o phaseOutcome) String() string {
	switch o {
	case outcomeSuccess:
		return "success"
	case outcomeTimeout:
		return "timeout"
	case outcomeShutdown:
		return "shutdown"
	case outcomeExecError:
		return "exec_error"
	default:
		panic(fmt.Sprintf("unhandled phaseOutcome: %d", int(o)))
	}
}

// classifyExecOutcome classifies a phase from its child's Wait error, which
// carries a context's error only when that context's stop reached the running
// child. A process group that outlived its SIGKILL fails the phase whatever
// ended the child, so it is checked before the timeout and shutdown arms.
func classifyExecOutcome(runErr error) phaseOutcome {
	switch {
	case runErr == nil:
		return outcomeSuccess
	case errors.Is(runErr, scheduler.ErrGroupSurvived):
		return outcomeExecError
	case errors.Is(runErr, context.DeadlineExceeded):
		return outcomeTimeout
	case errors.Is(runErr, context.Canceled):
		return outcomeShutdown
	default:
		return outcomeExecError
	}
}

// runOnceOutcome classifies how a single run-once scan (SCAN_INTERVAL=0)
// terminated: OK (exit 0), or non-zero for Failed (exec/timeout), Skipped
// (lock held elsewhere), or Interrupted (SIGTERM/SIGINT before completion).
type runOnceOutcome int

const (
	runOnceOK runOnceOutcome = iota
	runOnceFailed
	runOnceSkipped
	runOnceInterrupted
)

// classifyRunOnceOutcome's precedence is load-bearing: a real runErr outranks
// a lock skip, and a lock skip outranks an interrupt, so Interrupted is
// reported only for a run that started and neither failed nor was skipped --
// the asymmetry that lets a SIGTERM be a clean daemon stop yet a failed batch
// run for the one-shot.
func classifyRunOnceOutcome(ran bool, runErr, ctxErr error) runOnceOutcome {
	switch {
	case runErr != nil:
		return runOnceFailed
	case !ran:
		return runOnceSkipped
	case ctxErr != nil:
		return runOnceInterrupted
	default:
		return runOnceOK
	}
}
