package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jiaweisky/harbor/internal/fakeclitest"
)

// TestServerEndpointRespawnsWhenUnhealthy verifies a cached server that fails the
// liveness probe is replaced rather than reused forever.
func TestServerEndpointRespawnsWhenUnhealthy(t *testing.T) {
	var e ServerEndpoint

	spawns := 0
	spawn := func(context.Context) (string, error) {
		spawns++

		return fmt.Sprintf("http://127.0.0.1:%d", 8000+spawns), nil
	}

	ctx := context.Background()

	first, err := e.URLProbed(ctx, "", spawn, func(context.Context, string) bool { return true })
	if err != nil {
		t.Fatalf("first URL: %v", err)
	}
	if spawns != 1 {
		t.Fatalf("spawns = %d, want 1", spawns)
	}

	// Healthy: the cached URL is reused without spawning.
	again, err := e.URLProbed(ctx, "", spawn, func(context.Context, string) bool { return true })
	if err != nil || again != first || spawns != 1 {
		t.Fatalf("reuse: url=%q err=%v spawns=%d, want %q and 1 spawn", again, err, spawns, first)
	}

	// Unhealthy: the stale URL is dropped and a new server is spawned.
	second, err := e.URLProbed(ctx, "", spawn, func(_ context.Context, base string) bool { return base != first })
	if err != nil {
		t.Fatalf("second URL: %v", err)
	}
	if second == first || spawns != 2 {
		t.Fatalf("url=%q spawns=%d, want a new url after 2 spawns", second, spawns)
	}
}

// TestServerEndpointNeverRespawnsConfigured verifies a user-supplied base URL is
// returned as-is even when the probe rejects it: Harbor does not own that server.
func TestServerEndpointNeverRespawnsConfigured(t *testing.T) {
	var e ServerEndpoint

	spawned := false
	spawn := func(context.Context) (string, error) {
		spawned = true

		return "http://127.0.0.1:9999", nil
	}

	probe := func(context.Context, string) bool { return false }

	got, err := e.URLProbed(context.Background(), "http://example.test:1234/", spawn, probe)
	if err != nil {
		t.Fatalf("URLProbed: %v", err)
	}
	if got != "http://example.test:1234" {
		t.Fatalf("url = %q, want the configured one without a trailing slash", got)
	}
	if spawned {
		t.Fatal("a configured server must not be spawned")
	}
}

// TestTurnLimiterCapsConcurrency verifies the shared limiter admits at most n
// turns and that a nil limiter admits everything.
func TestTurnLimiterCapsConcurrency(t *testing.T) {
	lim := NewTurnLimiter(2)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if err := lim.Acquire(ctx); err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
	}

	// The third must block until ctx ends, since both slots are taken.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()

	if err := lim.Acquire(short); err == nil {
		t.Fatal("acquire beyond the limit must block until the context ends")
	}

	lim.Release()
	if err := lim.Acquire(ctx); err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
}

// TestTurnLimiterNilAdmitsAll verifies an unset limit never blocks.
func TestTurnLimiterNilAdmitsAll(t *testing.T) {
	var lim *TurnLimiter

	if err := lim.Acquire(context.Background()); err != nil {
		t.Fatalf("nil limiter must admit: %v", err)
	}

	lim.Release() // must not panic
}

// TestSpawnServerReadsStderrEndpoint verifies a server that prints its listening
// address to stderr (e.g. codebuddy's streamable-http endpoint) is discovered.
func TestSpawnServerReadsStderrEndpoint(t *testing.T) {
	script := fakeclitest.Path(t, "fake-server-stderr")
	r := NewRunner(0, true, "", nil, nil)
	defer r.Kill("t")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url, err := SpawnServer(ctx, context.Background(), r, "t", &Invocation{Bin: script}, 5*time.Second)
	if err != nil {
		t.Fatalf("SpawnServer: %v", err)
	}
	if want := "http://127.0.0.1:12345/api/v1/acp"; url != want {
		t.Fatalf("url = %q, want %q", url, want)
	}
}
