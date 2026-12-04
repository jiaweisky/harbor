package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ServerEndpoint resolves and caches a CLI server's base URL: the configured URL
// when set, otherwise the result of spawning the server on first use.
type ServerEndpoint struct {
	mu      sync.Mutex
	baseURL string
}

// URL returns the server base URL, spawning via spawn on first use when
// configured is empty. spawn is invoked at most once and its result is cached.
func (e *ServerEndpoint) URL(
	ctx context.Context, configured string, spawn func(context.Context) (string, error),
) (string, error) {
	return e.URLProbed(ctx, configured, spawn, nil)
}

// URLProbed is URL plus a liveness check. When probe is non-nil and rejects the
// cached base, the cache is dropped and the server is spawned again, so a server
// that died or wedged does not poison every later task until Harbor restarts.
// A configured base is never respawned: Harbor does not own that process, so it
// is returned as-is. The lock is held across probe and spawn, so concurrent
// callers share one replacement instead of starting several.
func (e *ServerEndpoint) URLProbed(
	ctx context.Context, configured string, spawn func(context.Context) (string, error),
	probe func(context.Context, string) bool,
) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if configured != "" {
		e.baseURL = strings.TrimRight(configured, "/")
		return e.baseURL, nil
	}

	if e.baseURL != "" {
		if probe == nil || probe(ctx, e.baseURL) {
			return e.baseURL, nil
		}

		e.baseURL = ""
	}

	base, err := spawn(ctx)
	if err != nil {
		return "", err
	}

	e.baseURL = base

	return base, nil
}

// SpawnServer starts a long-running server process via runner and waits until it
// reports its listening URL on stdout (see ListenURL). A failed or timed-out
// wait kills the process so a retry does not leak it. lifecycle bounds the
// process; ctx bounds only this wait. taskID identifies the process in runner.
func SpawnServer(
	ctx, lifecycle context.Context, runner *Runner, taskID string, inv *Invocation, timeout time.Duration,
) (string, error) {
	// The listening address may be printed to stdout (most servers) or stderr
	// (for example codebuddy's streamable-http endpoint); capture both. The
	// channel is buffered so either source can report without blocking.
	urlCh := make(chan string, 1)
	offer := func(line string) {
		if url, ok := ListenURL(line); ok {
			select {
			case urlCh <- url:
			default:
			}
		}
	}
	inv.StderrLine = offer

	events, err := runner.Start(lifecycle, taskID, inv, NewLineParser())
	if err != nil {
		return "", err
	}

	exited := make(chan struct{})
	go func() {
		defer close(exited)
		for ev := range events {
			if ev.Kind == EventTextDelta {
				offer(ev.Text)
			}
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case url := <-urlCh:
		return url, nil
	case <-exited:
		select {
		case url := <-urlCh:
			return url, nil
		default:
		}
		return "", fmt.Errorf("%s exited before listening", inv.Bin)
	case <-timer.C:
		runner.Kill(taskID)
		return "", fmt.Errorf("%s did not listen within %s", inv.Bin, timeout)
	case <-ctx.Done():
		runner.Kill(taskID)
		return "", ctx.Err()
	}
}
