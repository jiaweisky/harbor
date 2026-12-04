package codebuddy_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/codebuddy"
)

// TestRunTimeoutFollowsHarborDeadline verifies the run request tells codebuddy
// how long it may run, and that the value tracks the Harbor deadline rather
// than the codebuddy default of 30 minutes.
func TestRunTimeoutFollowsHarborDeadline(t *testing.T) {
	var got atomic.Int64
	var seen atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs", func(w http.ResponseWriter, r *http.Request) {
		seen.Store(true)

		v := r.Header.Get("x-codebuddy-run-timeout")
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Errorf("run timeout header %q is not an integer: %v", v, err)
		}

		got.Store(n)
		_, _ = w.Write([]byte(`{"data":{"runId":"run-1","status":"accepted"}}`))
	})
	mux.HandleFunc("/api/v1/runs/run-1/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"completed\",\"content\":{\"markdown\":\"ok\"}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{Name: "cb", BaseURL: srv.URL})

	const budget = 10 * time.Minute

	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	for range sess.Events() {
	}

	if !seen.Load() {
		t.Fatal("no run request")
	}

	// The Harbor budget plus the slack that keeps the Harbor deadline first.
	wantMin := budget.Milliseconds()
	if v := got.Load(); v < wantMin || v > wantMin+(60*time.Second).Milliseconds() {
		t.Fatalf("timeout = %dms, want about %dms (Harbor budget plus a little slack)", v, wantMin)
	}
}

// TestRunTimeoutIsUnlimitedWithoutDeadline verifies a task with no Harbor
// deadline disables the codebuddy timer instead of inheriting its 30-minute
// default, which would otherwise cut the task off on the CLI side.
func TestRunTimeoutIsUnlimitedWithoutDeadline(t *testing.T) {
	var got atomic.Int64
	var seen atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs", func(w http.ResponseWriter, r *http.Request) {
		seen.Store(true)
		got.Store(-1)

		if v := r.Header.Get("x-codebuddy-run-timeout"); v != "" {
			n, _ := strconv.ParseInt(v, 10, 64)
			got.Store(n)
		}

		_, _ = w.Write([]byte(`{"data":{"runId":"run-1","status":"accepted"}}`))
	})
	mux.HandleFunc("/api/v1/runs/run-1/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"completed\",\"content\":{\"markdown\":\"ok\"}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{Name: "cb", BaseURL: srv.URL})

	sess, err := ln.Start(context.Background(), &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	for range sess.Events() {
	}

	if !seen.Load() {
		t.Fatal("no run request")
	}

	if got.Load() != 0 {
		t.Fatalf("timeout = %d, want 0 (no limit) when Harbor has no deadline", got.Load())
	}
}

// TestHealthyProbesHealthEndpoint verifies the liveness probe reads the
// server's own health statement, which is what lets Harbor replace a dead
// server instead of failing every later task against the stale endpoint.
func TestHealthyProbesHealthEndpoint(t *testing.T) {
	var ok atomic.Bool
	ok.Store(true)

	var sawCSRF atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			t.Errorf("probe hit %q, want /api/v1/health", r.URL.Path)
			http.NotFound(w, r)

			return
		}

		if r.Header.Get("X-CodeBuddy-Request") == "1" {
			sawCSRF.Store(true)
		}

		if !ok.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"status": "ok"},
		})
	}))
	defer srv.Close()

	probe := codebuddy.Healthy(http.Header{"X-CodeBuddy-Request": {"1"}})

	if !probe(context.Background(), srv.URL) {
		t.Fatal("healthy server probed as down")
	}

	if !sawCSRF.Load() {
		t.Error("probe did not send the CSRF header")
	}

	ok.Store(false)

	if probe(context.Background(), srv.URL) {
		t.Fatal("server answering 503 probed as up")
	}

	if probe(context.Background(), "http://127.0.0.1:1") {
		t.Fatal("unreachable server probed as up")
	}
}
