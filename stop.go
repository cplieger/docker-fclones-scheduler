package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/cplieger/go/scheduler/v3"
)

// scanRequest is what the scan command sends: a scan, or with Stop the end of
// every scan that was asked for before.
type scanRequest struct {
	Stop bool `json:"stop,omitempty"`
	// id tells one stop from another.
	id uint64
}

var stopIDs atomic.Uint64

// UnmarshalJSON gives a stop that comes through the socket its id.
func (r *scanRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Stop bool `json:"stop"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = scanRequest{Stop: wire.Stop}
	if r.Stop {
		r.id = stopIDs.Add(1)
	}
	return nil
}

// errStoppedByHand is the cause a run ends with after scan --stop.
var errStoppedByHand = errors.New("stopped by the command scan --stop")

const (
	reasonNothingRan = "no scan was running"
	reasonOutlived   = "a process of fclones outlived the stop, see the container log"
)

// stopper ends runs on demand. A stop is a request in the same queue as the scans,
// so it is answered once every scan before it is over. While one waits there, the
// scan that runs is cancelled and no other starts.
type stopper struct {
	cancel context.CancelCauseFunc // of the run that goes on, nil without one
	// calls has each stop between its two calls, accepted and answer, which come in
	// any order: true after accepted, false after answer.
	calls map[uint64]bool
	mu    sync.Mutex
	// waiting counts the stops in the queue, calls that are true.
	waiting int
	// What the stops did since the last one was answered: ended or refused a scan,
	// and left one with a process that outlived it.
	ended, outlived bool
}

// accepted says that the queue took the stop. It ends the scan that runs, which was
// asked for before, unless the stop was answered already.
func (s *stopper) accepted(id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, answered := s.calls[id]; answered {
		delete(s.calls, id)
		return
	}
	s.note(id, true)
	s.waiting++
	s.end()
}

// refused says that a full queue did not take a stop. It ends the scan that runs, so
// there is room when the command asks again.
func (s *stopper) refused() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.end()
}

// answer ends the wait of a stop: ended when a stop has ended or refused a scan
// since the last answer, outlived when a process of one still runs.
func (s *stopper) answer(id uint64) (ended, outlived bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, told := s.calls[id]; told {
		delete(s.calls, id)
		s.waiting--
	} else {
		s.note(id, false)
	}
	ended, outlived = s.ended, s.outlived
	s.ended, s.outlived = false, false
	return ended, outlived
}

func (s *stopper) note(id uint64, told bool) {
	if s.calls == nil {
		s.calls = map[uint64]bool{}
	}
	s.calls[id] = told
}

func (s *stopper) end() {
	if s.cancel != nil {
		s.cancel(errStoppedByHand)
		s.cancel, s.ended = nil, true
	}
}

// begin returns the context of a scan, or false when a stop waits behind it. end
// takes how the scan ended and reports whether a stop ended it, which one that
// failed for another reason was not. No stop reaches the scan after that.
func (s *stopper) begin(parent context.Context) (ctx context.Context, end func(err error) (stopped bool), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting > 0 {
		s.ended = true
		return nil, nil, false
	}
	ctx, cancel := context.WithCancelCause(parent)
	s.cancel = cancel
	return ctx, func(err error) (stopped bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cancel = nil
		outlived := errors.Is(err, scheduler.ErrGroupSurvived)
		stopped = errors.Is(context.Cause(ctx), errStoppedByHand) && (err == nil || outlived)
		s.outlived = s.outlived || stopped && outlived
		cancel(nil)
		return stopped
	}, true
}
