package codebuddy_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/codebuddy"
)

// runRequest is the subset of the gateway message Harbor sends.
type runRequest struct {
	Source struct {
		Conversation struct {
			ID string `json:"id"`
		} `json:"conversation"`
	} `json:"source"`
	Payload struct {
		Text string `json:"text"`
	} `json:"payload"`
}

// fakeServer records run requests and streams a fixed reply.
type fakeServer struct {
	mu   sync.Mutex
	reqs []runRequest
	head bool // every request carried X-CodeBuddy-Request
}

func (f *fakeServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("X-CodeBuddy-Request") == "1" {
			f.head = true
		}
		var req runRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.reqs = append(f.reqs, req)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"runId":"run-1","status":"accepted"}}`))
	})
	mux.HandleFunc("/api/v1/runs/run-1/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\n" +
			`data: {"status":"completed","content":{"markdown":"pong"},"agent":{"sessionId":"ses_x",` +
			`"toolCalls":[{"name":"Write","file":"a.txt"}]}}` + "\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	})
	mux.HandleFunc("/api/v1/runs/run-1/cancel", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func TestServerLauncherStreamsChunks(t *testing.T) {
	var mu sync.Mutex
	streamed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"runId":"run-9","status":"accepted"}}`))
	})
	mux.HandleFunc("/api/v1/runs/run-9/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		mu.Lock()
		streamed = true
		mu.Unlock()
		_, _ = w.Write([]byte("event: message\n" +
			`data: {"status":"streaming","content":{"chunk":"he"}}` + "\n\n"))
		_, _ = w.Write([]byte("event: message\n" +
			`data: {"status":"streaming","content":{"chunk":"llo"}}` + "\n\n"))
		_, _ = w.Write([]byte("event: message\n" +
			`data: {"status":"completed","content":{"markdown":"hello"}}` + "\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{Name: "cb", BaseURL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var text string
	var done bool
	for ev := range sess.Events() {
		switch ev.Kind {
		case agent.EventTextDelta:
			text += ev.Text
		case agent.EventDone:
			done = true
		}
	}
	if !done {
		t.Fatal("no EventDone")
	}
	// The streamed chunks count once; the final full text must not duplicate
	// them.
	if text != "hello" {
		t.Fatalf("text = %q, want hello streamed once", text)
	}
	mu.Lock()
	defer mu.Unlock()
	if !streamed {
		t.Fatal("fake stream never ran")
	}
}

func TestServerLauncherTurn(t *testing.T) {
	f := &fakeServer{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{Name: "cb", BaseURL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var sessionID, text string
	var done bool
	var toolCalls []agent.Event
	for ev := range sess.Events() {
		switch ev.Kind {
		case agent.EventSession:
			sessionID = ev.SessionID
		case agent.EventTextDelta:
			text += ev.Text
		case agent.EventToolCall:
			toolCalls = append(toolCalls, ev)
		case agent.EventDone:
			done = true
		case agent.EventError:
			t.Fatalf("event error: %v", ev.Err)
		}
	}
	if !done {
		t.Fatal("no EventDone")
	}
	if text != "pong" {
		t.Fatalf("text = %q, want pong", text)
	}
	if len(toolCalls) != 1 || toolCalls[0].Tool != "Write" ||
		toolCalls[0].ToolInput["file"] != "a.txt" {
		t.Fatalf("tool calls = %+v, want one Write summary", toolCalls)
	}
	if sessionID == "" {
		t.Fatal("no session id reported for a new conversation")
	}
	if !f.head {
		t.Error("request missing X-CodeBuddy-Request header")
	}

	// A second turn with the reported session id must reuse it as the
	// conversation id so the CLI continues the same conversation.
	sess2, err := ln.Start(ctx, &agent.Request{Prompt: "again", SessionID: sessionID})
	if err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	for range sess2.Events() {
	}
	if len(f.reqs) != 2 {
		t.Fatalf("got %d run requests, want 2", len(f.reqs))
	}
	if got := f.reqs[1].Source.Conversation.ID; got != sessionID {
		t.Errorf("second run conversation = %q, want %q", got, sessionID)
	}
	if f.reqs[1].Payload.Text != "again" {
		t.Errorf("second run prompt = %q, want again", f.reqs[1].Payload.Text)
	}
}

// TestServerLauncherProbesRunActivity verifies the session reports itself busy
// while the run is active, which is what keeps the executor from failing a
// healthy run that emits nothing during a long tool.
func TestServerLauncherReportsActivityFromStream(t *testing.T) {
	release := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"runId":"run-7","status":"accepted"}}`))
	})
	// The run object answers for the whole run, which is what covers the silence
	// a running tool produces.
	mux.HandleFunc("/api/v1/runs/run-7", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"runId": "run-7", "active": true},
		})
	})
	mux.HandleFunc("/api/v1/runs/run-7/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")

		// The run starts accepted, streams a chunk, then completes. Those are the
		// only statuses this API publishes; the probe repeats them.
		frames := []string{
			"event: message\ndata: {\"status\":\"accepted\"}\n\n",
			"event: message\ndata: {\"status\":\"streaming\",\"content\":{\"chunk\":\"hi\"}}\n\n",
		}

		for _, f := range frames {
			if _, err := io.WriteString(w, f); err != nil {
				return
			}

			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}

		select {
		case <-r.Context().Done():
		case <-release:
		}

		_, _ = io.WriteString(w, "event: message\ndata: {\"status\":\"completed\",\"content\":{\"markdown\":\"hi\"}}\n\n")
		_, _ = io.WriteString(w, "event: done\ndata: {}\n\n")
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Deferred after srv.Close so it runs first: the blocked stream returns and
	// the server can shut down.
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{
		Name: "cb", Binary: "codebuddy", BaseURL: srv.URL,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Cancel() }()

	reporter, ok := sess.(agent.ActivityReporter)
	if !ok {
		t.Fatal("the codebuddy server session must report its activity")
	}

	// Accepted and streaming both mean the run is in progress.
	busySeen := time.Now().Add(2 * time.Second)
	for time.Now().Before(busySeen) {
		if busy, _ := reporter.Busy(context.Background()); busy {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	if busy, known := reporter.Busy(context.Background()); !known || !busy {
		t.Fatalf("busy=%v known=%v, want true/true while the run is accepted or streaming", busy, known)
	}

	// Completing the run ends it, and the probe follows the stream.
	unblock()

	idleSeen := time.Now().Add(3 * time.Second)
	for time.Now().Before(idleSeen) {
		if busy, _ := reporter.Busy(context.Background()); !busy {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	busy, known := reporter.Busy(context.Background())
	t.Fatalf("busy=%v known=%v, want false once the run completes", busy, known)
}

// TestACPBusyProbesServerStatus verifies the ACP-over-HTTP liveness probe reads
// the server's status object and refuses to answer for a different session.
func TestACPBusyProbesServerStatus(t *testing.T) {
	var busy atomic.Bool
	busy.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-CodeBuddy-Request") != "1" {
			http.Error(w, "missing csrf header", http.StatusBadRequest)

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"busy": busy.Load(), "activeSessionId": "ses_a"},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	probe := codebuddy.ACPBusy(http.Header{"X-CodeBuddy-Request": {"1"}})
	ctx := context.Background()

	if got, known := probe(ctx, srv.URL, "ses_a"); !known || !got {
		t.Fatalf("busy=%v known=%v, want true/true for the active session", got, known)
	}

	// A status naming another session says nothing about this one — including
	// when it reports idle, which would otherwise be read as "this turn died".
	if _, known := probe(ctx, srv.URL, "ses_other"); known {
		t.Fatal("a status for a different session must not be reported as known")
	}

	// The same holds while that other session is idle: the answer still belongs
	// to the session the status names, not to the one being probed.
	busy.Store(false)

	if _, known := probe(ctx, srv.URL, "ses_other"); known {
		t.Fatal("an idle status for a different session must not be reported as known")
	}

	busy.Store(true)

	busy.Store(false)

	if got, known := probe(ctx, srv.URL, "ses_a"); !known || got {
		t.Fatalf("busy=%v known=%v, want false/true once the server is idle", got, known)
	}
}

// TestServerLauncherFallsBackToRunObject verifies the run object answers while
// the stream is silent. The runs stream publishes nothing during a tool, so a long
// tool and a dead run look identical there; the run object stays in the server's
// task map for the whole run and is removed only when the run ends, which makes it
// the server's own statement that the run is still going.
func TestServerLauncherFallsBackToRunObject(t *testing.T) {
	var active atomic.Bool
	active.Store(true)

	release := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"runId":"run-9","status":"accepted"}}`))
	})
	mux.HandleFunc("/api/v1/runs/run-9", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-CodeBuddy-Request") != "1" {
			http.Error(w, "missing csrf header", http.StatusBadRequest)

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"runId": "run-9", "active": active.Load()},
		})
	})
	mux.HandleFunc("/api/v1/runs/run-9/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")

		// One chunk, then silence: the tool is running and emits nothing.
		_, _ = io.WriteString(w, "event: message\ndata: {\"status\":\"streaming\",\"content\":{\"chunk\":\"hi\"}}\n\n")

		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		select {
		case <-r.Context().Done():
		case <-release:
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{
		Name: "cb", Binary: "codebuddy", BaseURL: srv.URL,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Cancel() }()

	reporter := sess.(agent.ActivityReporter)

	// Wait for the streamed chunk to be consumed, then let the stream go quiet.
	time.Sleep(50 * time.Millisecond)

	// The stream is silent now. The run object says the run is active, so the
	// turn must be reported busy rather than failed.
	if busy, known := reporter.Busy(context.Background()); !known || !busy {
		t.Fatalf("busy=%v known=%v, want true/true while the run object says active", busy, known)
	}

	// Once the server drops the run, the same probe reports it finished.
	active.Store(false)

	if busy, known := reporter.Busy(context.Background()); !known || busy {
		t.Fatalf("busy=%v known=%v, want false/true once the run object reports inactive", busy, known)
	}
}

func TestServerLauncherStreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stream"):
			w.Header().Set("content-type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"failed\"}\n\n"))
		default:
			_, _ = w.Write([]byte(`{"data":{"runId":"run-1","status":"accepted"}}`))
		}
	}))
	defer srv.Close()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{Name: "cb", BaseURL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var failed bool
	for ev := range sess.Events() {
		if ev.Kind == agent.EventError {
			failed = true
		}
	}
	if !failed {
		t.Fatal("a failed run must emit an error event")
	}
}
