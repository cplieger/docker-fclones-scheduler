package main

import (
	"context"
	"errors"
	"sync"
)

// scanRequest is what the scan command sends: a scan, or with Stop the end of
// every scan that was asked for before.
type scanRequest struct {
	Stop bool `json:"stop,omitempty"`
}

// errStoppedByHand is the cause a run ends with after scan --stop.
var errStoppedByHand = errors.New("stopped by the command scan --stop")

const reasonNothingRan = "no scan was running"

// stopper ends runs on demand. A stop is a request in the same queue as the
// scans, so it is answered once every scan before it is over. Until then the
// one that runs is cancelled, and those that wait never start.
type stopper struct {
	cancel context.CancelCauseFunc // of the run that goes on, nil without one
	mu     sync.Mutex
	// waiting counts the stops that were accepted and are not answered yet. It is
	// below zero while one is answered before accepted heard of it.
	waiting int
	ended   int // the runs those stops ended
}

// accepted begins a stop.
func (s *stopper) accepted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting++
	if s.waiting > 0 && s.cancel != nil {
		s.cancel(errStoppedByHand)
		s.ended++
		s.cancel = nil
	}
}

// answered ends a stop, and reports whether it ended any run.
func (s *stopper) answered() (found bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting--
	found = s.ended > 0
	if s.waiting <= 0 {
		s.ended = 0
	}
	return found
}

// begin returns the context of a run, or false when a stop that came after it was
// asked for says that it must not start. end is to be called when it is over.
func (s *stopper) begin(parent context.Context) (ctx context.Context, end func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting > 0 {
		s.ended++
		return nil, nil, false
	}
	ctx, cancel := context.WithCancelCause(parent)
	s.cancel = cancel
	return ctx, func() {
		s.mu.Lock()
		s.cancel = nil
		s.mu.Unlock()
		cancel(nil)
	}, true
}
