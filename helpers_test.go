package main

import (
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
)

// captureLogs installs a text handler at level over a builder as the default
// logger for the test and returns that builder. Tests using it must NOT be
// parallel (the default logger is process-global).
func captureLogs(t *testing.T, level slog.Level) *strings.Builder {
	t.Helper()
	var logs strings.Builder
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level})))
	return &logs
}

// stderrOf runs fn with os.Stderr redirected to a pipe and returns what fn
// wrote there. The pipe is drained while fn runs, so a large write cannot
// block it, and a callback that panics or calls t.Fatal still restores
// os.Stderr and ends the reader. Tests using it must NOT be parallel
// (os.Stderr is process-global).
func stderrOf(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	orig := os.Stderr
	os.Stderr = w
	closeErr := func() (err error) {
		defer func() {
			os.Stderr = orig
			err = w.Close()
		}()
		fn()
		return nil
	}()
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	return string(<-done)
}

// TestStderrOf_releasesItsReaderWhenTheCallbackPanics pins stderrOf's
// cleanup on an abnormal exit: a callback that panics or calls t.Fatal
// (runtime.Goexit) must still restore os.Stderr and end the pipe reader,
// which otherwise blocks forever on a send nobody receives.
func TestStderrOf_releasesItsReaderWhenTheCallbackPanics(t *testing.T) {
	orig := os.Stderr
	func() {
		defer func() { _ = recover() }()
		stderrOf(t, func() { panic("callback failed") })
	}()
	if os.Stderr != orig {
		t.Fatal("os.Stderr not restored after the callback panicked")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, ".stderrOf.func") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stderrOf's reader goroutine still running 5s after the callback panicked:\n%s", stacks)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
