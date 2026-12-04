package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestServerPoolKeysByDirectory verifies two workdirs get two servers, which is
// the whole point: a server-mode CLI reads its working directory from the
// process, so one shared server would run every context in one tree.
func TestServerPoolKeysByDirectory(t *testing.T) {
	var spawned []string
	var mu sync.Mutex

	p := NewServerPool(PoolConfig{
		Spawn: func(_ context.Context, dir string) (string, error) {
			mu.Lock()
			defer mu.Unlock()

			spawned = append(spawned, dir)

			return "http://" + dir, nil
		},
	})

	ctx := context.Background()

	a, releaseA, err := p.Acquire(ctx, "/w/a")
	if err != nil {
		t.Fatalf("acquire a: %v", err)
	}

	defer releaseA()

	b, releaseB, err := p.Acquire(ctx, "/w/b")
	if err != nil {
		t.Fatalf("acquire b: %v", err)
	}

	defer releaseB()

	if a == b {
		t.Fatalf("both workdirs got %q; each needs its own server", a)
	}

	if len(spawned) != 2 {
		t.Fatalf("spawned %v, want two distinct servers", spawned)
	}
}

// TestServerPoolReusesDirectoryServer verifies a context's later turns find its
// directory's server warm instead of starting another.
func TestServerPoolReusesDirectoryServer(t *testing.T) {
	var spawns atomic.Int32

	p := NewServerPool(PoolConfig{
		Spawn: func(_ context.Context, dir string) (string, error) {
			spawns.Add(1)

			return "http://" + dir, nil
		},
	})

	ctx := context.Background()

	first, release, err := p.Acquire(ctx, "/w/a")
	if err != nil {
		t.Fatalf("first: %v", err)
	}

	release()

	second, release2, err := p.Acquire(ctx, "/w/a")
	if err != nil {
		t.Fatalf("second: %v", err)
	}

	defer release2()

	if first != second {
		t.Fatalf("url = %q then %q, want the same server", first, second)
	}

	if got := spawns.Load(); got != 1 {
		t.Fatalf("spawns = %d, want 1", got)
	}
}

// TestServerPoolReplacesDeadServer verifies a server that stopped answering is
// replaced rather than reused.
func TestServerPoolReplacesDeadServer(t *testing.T) {
	var alive atomic.Bool
	alive.Store(true)

	var spawns atomic.Int32

	p := NewServerPool(PoolConfig{
		Spawn: func(_ context.Context, dir string) (string, error) {
			return fmt.Sprintf("http://%s/%d", dir, spawns.Add(1)), nil
		},
		Probe: func(context.Context, string) bool { return alive.Load() },
	})

	ctx := context.Background()

	first, release, err := p.Acquire(ctx, "/w/a")
	if err != nil {
		t.Fatalf("first: %v", err)
	}

	release()

	// The server died: the probe now rejects whatever is cached.
	alive.Store(false)

	second, release2, err := p.Acquire(ctx, "/w/a")
	if err != nil {
		t.Fatalf("second: %v", err)
	}

	defer release2()

	if first == second {
		t.Fatalf("url = %q both times, want a replacement", first)
	}
}

// TestServerPoolEvictsIdleAtCapacity verifies the pool stays bounded: with space
// for one server, a second directory replaces the first once it is idle.
func TestServerPoolEvictsIdleAtCapacity(t *testing.T) {
	var stopped []string

	p := NewServerPool(PoolConfig{
		Capacity: 1,
		Spawn: func(_ context.Context, dir string) (string, error) {
			return "http://" + dir, nil
		},
		Stop: func(dir string) { stopped = append(stopped, dir) },
	})

	ctx := context.Background()

	_, release, err := p.Acquire(ctx, "/w/a")
	if err != nil {
		t.Fatalf("a: %v", err)
	}

	release()

	_, releaseB, err := p.Acquire(ctx, "/w/b")
	if err != nil {
		t.Fatalf("b: %v", err)
	}

	defer releaseB()

	if len(stopped) != 1 || stopped[0] != "/w/a" {
		t.Fatalf("stopped = %v, want [/w/a]", stopped)
	}

	if got := p.Len(); got != 1 {
		t.Fatalf("pool holds %d servers, want 1", got)
	}
}

// TestServerPoolRefusesToEvictBusy verifies a server with a turn in flight is
// never evicted; the pool reports the misconfiguration instead of breaking a
// running turn.
func TestServerPoolRefusesToEvictBusy(t *testing.T) {
	p := NewServerPool(PoolConfig{
		Capacity: 1,
		Spawn: func(_ context.Context, dir string) (string, error) {
			return "http://" + dir, nil
		},
	})

	ctx := context.Background()

	_, release, err := p.Acquire(ctx, "/w/a")
	if err != nil {
		t.Fatalf("a: %v", err)
	}

	defer release()

	if _, _, err := p.Acquire(ctx, "/w/b"); !errors.Is(err, ErrNoServer) {
		t.Fatalf("err = %v, want ErrNoServer", err)
	}
}

// TestServerTaskKeyIsPerDirectory verifies the runner key differs per directory
// (so one server's kill cannot disturb another's) and is stable for one, so a
// replacement reuses the same record.
func TestServerTaskKeyIsPerDirectory(t *testing.T) {
	a := ServerTaskKey("cb", "/w/a")
	b := ServerTaskKey("cb", "/w/b")
	again := ServerTaskKey("cb", "/w/a")

	if a == b {
		t.Fatalf("%q used for two directories", a)
	}

	if a != again {
		t.Fatalf("%q then %q; the key must be stable for one directory", a, again)
	}

	if !strings.HasPrefix(a, "cb:server:") {
		t.Fatalf("key %q must keep the server prefix", a)
	}

	if fmt.Sprintf("%q", a) == fmt.Sprintf("%q", b) {
		t.Fatal("keys must differ")
	}
}
