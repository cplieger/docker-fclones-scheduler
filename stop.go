package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
)

// scanRequest is what the scan command sends: a scan, or with Stop the end of
// every scan that was asked for before.
type scanRequest struct {
	Stop bool `json:"stop,omitempty"`
	// number orders the requests as they come in.
	number uint64
}

var requests atomic.Uint64

func newScanRequest() scanRequest { return scanRequest{number: requests.Add(1)} }

// UnmarshalJSON numbers a request that comes through the socket.
func (r *scanRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Stop bool `json:"stop"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = newScanRequest()
	r.Stop = wire.Stop
	return nil
}

// errStoppedByHand is the cause a run ends with after scan --stop.
var errStoppedByHand = errors.New("stopped by the command scan --stop")

const (
	reasonNothingRan = "no scan was running"
	reasonOutlived   = "a process of fclones outlived the stop, see the container log"
)

// stopper ends runs on demand. A stop is a request in the same queue as the scans,
// so it is answered once every scan before it is over. Until then the one that runs
// is cancelled, and those that wait never start.
type stopper struct {
	cancel context.CancelCauseFunc // of the run that goes on, nil without one
	mu     sync.Mutex
	// Each of these is the number of a request, the highest there was.
	running  uint64 // the run cancel belongs to
	upTo     uint64 // a stop: every scan before it is to end
	answered uint64 // a stop that was answered
	ended    uint64 // a scan that a stop ended or kept from starting
	stuck    uint64 // a scan that failed at its stop
}

// stop ends every scan that was asked for before the stop with this number. A
// second call for the same stop does nothing more.
func (s *stopper) stop(number uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upTo = max(s.upTo, number)
	if s.cancel != nil && s.running < number {
		s.cancel(errStoppedByHand)
		s.cancel = nil
		s.ended = max(s.ended, s.running)
	}
}

// answer ends the wait of the stop with this number: found when it ended a scan,
// stuck when one of those failed at its end. The queue may get here before the
// server has said that it took the stop.
func (s *stopper) answer(number uint64) (found, stuck bool) {
	s.stop(number)
	s.mu.Lock()
	defer s.mu.Unlock()
	found, stuck = s.ended > s.answered, s.stuck > s.answered
	s.answered = max(s.answered, number)
	return found, stuck
}

// begin returns the context of the scan with this number, or false when a stop that
// came after it says that it must not start. end takes how the run ended and
// reports whether a stop ended it; no stop reaches the run after that.
func (s *stopper) begin(parent context.Context, number uint64) (ctx context.Context, end func(err error) (stopped bool), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if number < s.upTo {
		s.ended = max(s.ended, number)
		return nil, nil, false
	}
	ctx, cancel := context.WithCancelCause(parent)
	s.cancel, s.running = cancel, number
	return ctx, func(err error) (stopped bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cancel = nil
		stopped = errors.Is(context.Cause(ctx), errStoppedByHand)
		if stopped && err != nil {
			s.stuck = max(s.stuck, number)
		}
		cancel(nil)
		return stopped
	}, true
}
