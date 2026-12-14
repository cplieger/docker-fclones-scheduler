package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
)

// getReadyz serves one GET /readyz from h and returns its status.
func getReadyz(h http.Handler) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec.Code
}

// useTempPaths moves every path serve touches outside the container into a
// fresh directory and returns the trigger socket's path. Tests using it must
// NOT be parallel (the paths are package vars).
func useTempPaths(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	prevSock, prevStamp, prevCompleted, prevLock, prevReports := socketPath, stampPath, completedStampPath, scanLockPath, reportDir
	socketPath = filepath.Join(dir, "sock", "trigger.sock")
	stampPath, completedStampPath = filepath.Join(dir, "last-run"), filepath.Join(dir, "last-completed")
	scanLockPath, reportDir = filepath.Join(dir, "lock"), dir
	t.Cleanup(func() {
		socketPath, stampPath, completedStampPath, scanLockPath, reportDir = prevSock, prevStamp, prevCompleted, prevLock, prevReports
	})
	return socketPath
}

// TestReadiness pins the handler's three answers: 503 until it is opened,
// 200 while the context it was opened with lives, and 503 from that
// context's end, the start of shutdown.
func TestReadiness(t *testing.T) {
	var r readiness
	if got := getReadyz(&r); got != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz before opening = %d, want 503", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	r.openUntil(ctx)
	if got := getReadyz(&r); got != http.StatusOK {
		t.Errorf("GET /readyz once opened = %d, want 200", got)
	}
	cancel()
	if got := getReadyz(&r); got != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz once shutdown started = %d, want 503", got)
	}
}

// TestServe_readyzWaitsForTheTriggerSocket pins /readyz in the daemon modes,
// which share runDaemon: the ops listener answers 200 only once a `scan` sent
// to the trigger socket runs to its result, 503 from the start of shutdown,
// and never 200 when the socket cannot be bound.
func TestServe_readyzWaitsForTheTriggerSocket(t *testing.T) {
	t.Run("serving", func(t *testing.T) {
		sock := useTempPaths(t)
		gatedFclones(t)()
		addr := freeAddr(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := &readiness{}
		done := make(chan error, 1)
		go func() {
			done <- serve(ctx, &config{Mode: modeExternal, Action: actionGroup, MetricsListenAddr: addr}, health.NewStatus(), ready)
		}()

		client := &http.Client{Timeout: 5 * time.Second}
		for deadline, code := time.Now().Add(10*time.Second), 0; code != http.StatusOK; {
			if time.Now().After(deadline) {
				t.Fatalf("GET /readyz on the ops listener never answered 200; last status %d", code)
			}
			time.Sleep(10 * time.Millisecond)
			if resp, err := client.Get("http://" + addr + "/readyz"); err == nil {
				code = resp.StatusCode
				_ = resp.Body.Close()
			}
		}
		// A dial alone succeeds against the kernel's backlog with nothing
		// serving it: a ready daemon runs a submitted scan to its result.
		submitCtx, stopSubmit := context.WithTimeout(t.Context(), 5*time.Second)
		defer stopSubmit()
		final, err := trigger.Submit(submitCtx, sock, struct{}{}, nil)
		if err != nil {
			t.Fatalf("scan submitted once GET /readyz answered 200: %v, want the run's result within 5s", err)
		}
		if final.Kind != trigger.EventDone || final.OK {
			t.Errorf("scan submitted once ready ended with %+v, want a done event reporting the fake fclones' failure", final)
		}

		cancel()
		if got := getReadyz(ready); got != http.StatusServiceUnavailable {
			t.Errorf("GET /readyz once shutdown started = %d, want 503", got)
		}
		if err := <-done; err != nil {
			t.Errorf("serve after shutdown = %v, want nil", err)
		}
	})
	t.Run("socket refused", func(t *testing.T) {
		sock := useTempPaths(t)
		if err := os.Mkdir(filepath.Dir(sock), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ready := &readiness{}
		err := serve(t.Context(), &config{Mode: modeExternal, Action: actionGroup, MetricsListenAddr: freeAddr(t)}, health.NewStatus(), ready)
		if err == nil {
			t.Fatal("serve with a regular file at the socket path = nil, want the bind refused")
		}
		if got := getReadyz(ready); got != http.StatusServiceUnavailable {
			t.Errorf("GET /readyz after the trigger socket was refused = %d, want 503", got)
		}
	})
}

// gatedFclones swaps defaultCommandRunner for an fclones that waits until
// the returned release is called and then exits 1, so a run stays in flight
// for as long as a test needs. Tests using it must NOT be parallel.
func gatedFclones(t *testing.T) (release func()) {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "gate")
	prev := defaultCommandRunner
	defaultCommandRunner = func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return scheduler.NewCommandRunner(scheduler.DefaultGrace)(ctx, "sh", "-c", `while [ ! -e "$1" ]; do sleep 0.01; done; exit 1`, "gatedFclones", gate)
	}
	t.Cleanup(func() { defaultCommandRunner = prev })
	var once sync.Once
	release = func() {
		once.Do(func() {
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(release)
	return release
}

// firstReadyz polls GET /readyz on addr until the listener answers and
// returns that first answer's status.
func firstReadyz(t *testing.T, addr string) int {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("GET /readyz on %s never answered", addr)
		}
		if resp, err := client.Get("http://" + addr + "/readyz"); err == nil {
			_ = resp.Body.Close()
			return resp.StatusCode
		}
	}
}

// TestServe_readyzInRunOnceMode pins run-once's /readyz: it has nothing to
// wait on, so the live ops listener's first answer is 200; it answers 503
// from the end of the run, before the ops drain starts; and a refused ops
// bind never opens it.
func TestServe_readyzInRunOnceMode(t *testing.T) {
	t.Run("serving", func(t *testing.T) {
		useTempPaths(t)
		release := gatedFclones(t)
		addr := freeAddr(t)
		ready := &readiness{}
		done := make(chan error, 1)
		go func() {
			done <- serve(t.Context(), &config{Mode: modeOnce, Action: actionGroup, MetricsListenAddr: addr}, health.NewStatus(), ready)
		}()

		if got := firstReadyz(t, addr); got != http.StatusOK {
			t.Errorf("first GET /readyz answered while the run lasts = %d, want 200", got)
		}

		// The drain closes the listener first and then every connection with no
		// request in flight, so no probe can be held into it: the answer the
		// handler gives once the listener refuses connections is the drain's.
		release()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the ops listener still accepts connections 10s after the run was released")
			}
			c, err := net.Dial("tcp", addr)
			if err != nil {
				break
			}
			_ = c.Close()
		}
		if got := getReadyz(ready); got != http.StatusServiceUnavailable {
			t.Errorf("GET /readyz once the run ended and the ops drain began = %d, want 503", got)
		}
		if err := <-done; err == nil {
			t.Error("serve after a failed run-once scan = nil, want the run's error")
		}
	})
	t.Run("ops bind refused", func(t *testing.T) {
		refused := &readiness{}
		if err := serve(t.Context(), &config{Mode: modeOnce, MetricsListenAddr: "not-a-port"}, health.NewStatus(), refused); err == nil {
			t.Fatal("serve with METRICS_LISTEN_ADDR=not-a-port = nil, want an error")
		}
		if got := getReadyz(refused); got != http.StatusServiceUnavailable {
			t.Errorf("GET /readyz after a refused ops bind = %d, want 503", got)
		}
	})
}
