package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// buffer is a log target that is safe to read while the server runs.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestServerStartsLoadsAndStops(t *testing.T) {
	url := os.Getenv("TEST_MAIN_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MAIN_DATABASE_URL is not set")
	}
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	log, ctx := &buffer{}, t.Context()
	vars := env(map[string]string{"DATABASE_URL": url, "PORT": port})

	if err := run(ctx, slog.New(slog.NewJSONHandler(log, nil)), vars); err == nil {
		t.Error("expected an error while the port is taken")
	}
	_ = l.Close()

	done := make(chan int, 1)
	go func() { done <- serve(log, vars) }()
	waitFor(t, "readiness", func() bool {
		r, err := http.Get("http://localhost:" + port + "/readyz")
		if err != nil {
			return false
		}
		_ = r.Body.Close()
		return r.StatusCode == http.StatusOK
	})
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil { // as Render does on each deploy
		t.Fatal(err)
	}
	if code := <-done; code != 0 {
		t.Errorf("exit code %d after SIGTERM", code)
	}
}

func TestBadSettingsStopTheServer(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"DATABASE_URL":     {},
		"AGENT_PAUSE_DAYS": {"DATABASE_URL": "x", "AGENT_PAUSE_DAYS": "seven"}, // a typo must not switch a safety limit off
	} {
		if err := run(t.Context(), slog.New(slog.DiscardHandler), env(vars)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if code := serve(io.Discard, env(nil)); code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
}

func TestStartRetriesUntilStopped(t *testing.T) {
	log := &buffer{}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		start(ctx, slog.New(slog.NewJSONHandler(log, nil)), nil, "postgres://u:hunter2@h:bad/x")
		close(done)
	}()
	waitFor(t, "a retry", func() bool { return strings.Contains(log.String(), "retrying") })
	stop()
	<-done
	if strings.Contains(log.String(), "hunter2") {
		t.Error("the log holds the database password")
	}
}
