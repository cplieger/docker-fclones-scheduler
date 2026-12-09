package main

import (
	"context"
	"net/http"
	"sync/atomic"
)

// readiness answers /readyz: 503 until openUntil, 200 while that context
// lives, and 503 from its end (the start of shutdown, or the end of a
// run-once run) through the drain the ops listener still answers in. It reads
// no run verdict: a failed scan is /healthz's, and never stops the app taking
// a `scan` trigger.
type readiness struct {
	// done is the opening context's Done channel; nil until opened.
	done atomic.Pointer[<-chan struct{}]
}

// openUntil marks the app ready until ctx ends.
func (r *readiness) openUntil(ctx context.Context) {
	done := ctx.Done()
	r.done.Store(&done)
}

func (r *readiness) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	done := r.done.Load()
	if done == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	select {
	case <-*done:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
	}
}
