package main

import (
	"log/slog"
	"time"

	"github.com/cplieger/go/measure/v3"
)

// phaseLogEvery is how often the log says that a phase still runs: a scan may
// take hours, and says nothing by itself.
const phaseLogEvery = 10 * time.Minute

// phaseWatch shows a run while it goes on, in the figures and the log.
type phaseWatch struct{ started *measure.LabeledGauge }

func newPhaseWatch() phaseWatch {
	return phaseWatch{started: measure.NewLabeledGauge("phase_started_timestamp_seconds",
		"Unix time the phase that runs now started; 0 for one that does not run.", measure.UnitSeconds, []string{"phase"},
		measure.WithValues("phase", phases...))}
}

// begin shows phase as running until end is called, which has to happen once.
func (w phaseWatch) begin(log *slog.Logger, phase string) (end func()) {
	start := time.Now()
	w.started.Set(unixSeconds(start), phase)
	over := make(chan struct{})
	go func() {
		tick := time.NewTicker(phaseLogEvery)
		defer tick.Stop()
		for {
			select {
			case <-over:
				return
			case <-tick.C:
				log.Info("run.phase.running", "phase", phase, logKeyDurationS, seconds(time.Since(start)))
			}
		}
	}()
	return func() {
		// Without a wait: a log that takes no line must not hold up the run.
		close(over)
		w.started.Set(0, phase)
	}
}
