package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestServerEndpointRespawnsAfterFailedProbe covers the case a liveness probe
// exists for: a server that was spawned successfully, then died. The cached URL
// must be dropped so the next task starts a new server, not inheriting an
// endpoint that answers nothing.
func TestServerEndpointRespawnsAfterFailedProbe(t *testing.T) {
	var e ServerEndpoint

	var spawns atomic.Int32

	spawn := func(context.Context) (string, error) {
		n := spawns.Add(1)

		return fmt.Sprintf("http://127.0.0.1:%d", 9000+int(n)), nil
	}

	ctx := context.Background()
	healthy := func(context.Context, string) bool { return true }

	first, err := e.URLProbed(ctx, "", spawn, healthy)
	if err != nil {
		t.Fatalf("first: %v", err)
	}

	// The server died: every probe now rejects whatever is cached.
	dead := func(context.Context, string) bool { return false }

	second, err := e.URLProbed(ctx, "", spawn, dead)
	if err != nil {
		t.Fatalf("second: %v", err)
	}

	if second == first {
		t.Fatalf("url = %q, want a fresh one after the probe rejected %q", second, first)
	}

	if got := spawns.Load(); got != 2 {
		t.Fatalf("spawns = %d, want 2", got)
	}
}

// TestServerEndpointProbeIsBoundedByCaller verifies the probe cannot hang the
// task: the caller owns the deadline, and a server that never answers fails the
// probe rather than blocking Start forever.
func TestServerEndpointProbeIsBoundedByCaller(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Hold the request open until the caller gives up on it. The handler
		// waits on the request context, not on an external channel, so it
		// returns as soon as the probe's deadline expires; blocking on a test
		// channel would keep the server's Close waiting after the test ends.
		<-r.Context().Done()
	}))
	defer srv.Close()

	var e ServerEndpoint

	spawned := false
	spawn := func(context.Context) (string, error) {
		spawned = true

		return "http://127.0.0.1:9999", nil
	}

	// A probe that honours its context deadline, as the launchers' do.
	probe := func(ctx context.Context, _ string) bool {
		ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		if err != nil {
			return false
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}

	// Seed a cached URL: the first probe is never consulted on an empty cache.
	always := func(context.Context, string) bool { return true }

	if _, err := e.URLProbed(context.Background(), "", spawn, always); err != nil {
		t.Fatalf("seed: %v", err)
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = e.URLProbed(context.Background(), "", spawn, probe)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("URLProbed blocked on an unresponsive probe")
	}

	if !spawned {
		t.Fatal("a rejected server must be respawned")
	}
}
