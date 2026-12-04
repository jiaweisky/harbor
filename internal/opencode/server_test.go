package opencode_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/cli"
	"github.com/jiaweisky/harbor/internal/opencode"
)

// fakeServer is a minimal stand-in for `opencode serve`.
func fakeServer(t *testing.T) (*httptest.Server, *int32, *int32) {
	t.Helper()
	var creates, prompts int32
	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		atomic.AddInt32(&creates, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&prompts, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"parts": []map[string]any{{"type": "step-start"}, {"type": "text", "text": "hello"}},
		})
	})
	mux.HandleFunc("/session/ses_test/abort", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	return srv, &creates, &prompts
}

func drain(sess agent.Session) []agent.Event {
	var got []agent.Event
	for ev := range sess.Events() {
		got = append(got, ev)
	}
	return got
}

func TestServerLauncherTurn(t *testing.T) {
	srv, creates, prompts := fakeServer(t)
	defer srv.Close()

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	evs := drain(sess)
	if len(evs) != 3 ||
		evs[0].Kind != agent.EventSession || evs[0].SessionID != "ses_test" ||
		evs[1].Kind != agent.EventTextDelta || evs[1].Text != "hello" ||
		evs[2].Kind != agent.EventDone {
		t.Fatalf("events = %+v", evs)
	}
	if *creates != 1 || *prompts != 1 {
		t.Fatalf("creates=%d prompts=%d", *creates, *prompts)
	}

	// Reusing the session must not create another one.
	sess2, err := ln.Start(ctx, &agent.Request{Prompt: "again", SessionID: "ses_test"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	evs = drain(sess2)
	if len(evs) != 2 || evs[0].Kind != agent.EventTextDelta || evs[1].Kind != agent.EventDone {
		t.Fatalf("resume events = %+v", evs)
	}
	if *creates != 1 || *prompts != 2 {
		t.Fatalf("creates=%d prompts=%d, want 1 and 2", *creates, *prompts)
	}
}

func TestServerLauncherStreamsDeltas(t *testing.T) {
	sent := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		const frame = "data: {\"type\":\"message.part.delta\",\"properties\":" +
			"{\"sessionID\":\"ses_test\",\"field\":\"text\",\"delta\":%q}}\n\n"
		for _, d := range []string{"he", "llo"} {
			fmt.Fprintf(w, frame, d)
			if flusher != nil {
				flusher.Flush()
			}
		}
		close(sent)
		<-r.Context().Done()
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, _ *http.Request) {
		<-sent
		time.Sleep(150 * time.Millisecond) // let the client read the deltas first
		_ = json.NewEncoder(w).Encode(map[string]any{
			"parts": []map[string]any{{"type": "text", "text": "hello"}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	evs := drain(sess)
	if len(evs) != 4 ||
		evs[0].Kind != agent.EventSession ||
		evs[1].Text != "he" || evs[2].Text != "llo" ||
		evs[3].Kind != agent.EventDone {
		t.Fatalf("events = %+v, want streamed deltas", evs)
	}
}

func TestServerLauncherForwardsToolParts(t *testing.T) {
	sent := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		frames := []string{
			`{"type":"message.part.updated","properties":{"sessionID":"ses_test","part":{"id":"prt_1",` +
				`"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"ls"}}}}}`,
			`{"type":"message.part.updated","properties":{"sessionID":"ses_test","part":{"id":"prt_1",` +
				`"type":"tool","tool":"bash","state":{"status":"completed",` +
				`"input":{"command":"ls"},"output":"main.go"}}}}`,
		}
		for _, f := range frames {
			fmt.Fprint(w, "data: "+f+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
		close(sent)
		<-r.Context().Done()
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, _ *http.Request) {
		<-sent
		time.Sleep(150 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"parts": []map[string]any{{"type": "text", "text": "done"}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	evs := drain(sess)
	if len(evs) != 5 || evs[0].Kind != agent.EventSession ||
		evs[1].Kind != agent.EventToolCall || evs[1].Tool != "bash" ||
		evs[2].Kind != agent.EventToolResult || evs[2].Text != "main.go" ||
		evs[3].Kind != agent.EventTextDelta || evs[3].Text != "done" ||
		evs[4].Kind != agent.EventDone {
		t.Fatalf("events = %+v, want session, tool call, tool result, reply text, done", evs)
	}
}

// TestServerLauncherKeepsConfiguredServer verifies the liveness probe never
// replaces a server Harbor does not own: BaseURL points at a process Harbor did
// not spawn, so respawning would be wrong (and there is nothing to kill).
func TestServerLauncherKeepsConfiguredServer(t *testing.T) {
	var healthCalls int32
	var creates int32

	mux := http.NewServeMux()
	mux.HandleFunc("/global/health", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&healthCalls, 1)
		http.Error(w, "down", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&creates, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"parts": []map[string]any{{"type": "text", "text": "ok"}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	drain(sess)

	if atomic.LoadInt32(&creates) != 1 {
		t.Fatalf("creates = %d, want 1", atomic.LoadInt32(&creates))
	}
	if atomic.LoadInt32(&healthCalls) != 0 {
		t.Fatalf("healthCalls = %d, want 0 for a configured server", atomic.LoadInt32(&healthCalls))
	}
}

// TestServerLauncherCapsConcurrentTurns verifies MaxConcurrent bounds simultaneous
// turns in server mode: the process is long-lived, so the runner's process
// semaphore never applies and the cap must be enforced per turn.
func TestServerLauncherCapsConcurrentTurns(t *testing.T) {
	release := make(chan struct{})
	var inFlight, peak int32

	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			cur := atomic.LoadInt32(&peak)
			if n <= cur || atomic.CompareAndSwapInt32(&peak, cur, n) {
				break
			}
		}
		<-release
		atomic.AddInt32(&inFlight, -1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"parts": []map[string]any{{"type": "text", "text": "ok"}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(), MaxConcurrent: 2,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			// Start blocks while the turn slots are taken, so it must run in the
			// goroutine too.
			sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
			if err != nil {
				return
			}

			drain(sess)
		}()

		// Give the first turns time to reach the server before queuing the rest.
		time.Sleep(20 * time.Millisecond)
	}

	close(release)
	wg.Wait()

	if got := atomic.LoadInt32(&peak); got > 2 {
		t.Fatalf("peak simultaneous turns = %d, want <= 2", got)
	}
}

// TestServerLauncherSeparatesReasoningFromReply verifies a reasoning delta is
// delivered as thinking, not as reply text. A delta names its part but not the
// part's type, and the field is "text" for both, so the type has to be learned
// from the part's own update; otherwise the model's thoughts land in the answer.
func TestServerLauncherSeparatesReasoningFromReply(t *testing.T) {
	// The prompt returns only once the frames are on the wire, so the turn cannot
	// finish before the stream drained and the assertion below is deterministic.
	framesSent := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-framesSent:
		case <-r.Context().Done():
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"parts": []map[string]any{{"type": "text", "text": "ONE"}},
		})
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		frames := []string{
			// The reasoning part announces its type before any delta refers to it.
			`{"type":"message.part.updated","properties":{"sessionID":"ses_test","part":{"id":"prt_r",` +
				`"type":"reasoning","text":""}}}`,
			`{"type":"message.part.delta","properties":{"sessionID":"ses_test","partID":"prt_r",` +
				`"field":"text","delta":"I should say ONE"}}`,
			// The reply part does the same, then streams its own text.
			`{"type":"message.part.updated","properties":{"sessionID":"ses_test","part":{"id":"prt_t",` +
				`"type":"text","text":""}}}`,
			`{"type":"message.part.delta","properties":{"sessionID":"ses_test","partID":"prt_t","field":"text","delta":"ONE"}}`,
		}

		for _, f := range frames {
			fmt.Fprint(w, "data: "+f+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}

		close(framesSent)

		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	evs := drain(sess)

	var text, thinking string
	for _, ev := range evs {
		switch ev.Kind {
		case agent.EventTextDelta:
			text += ev.Text
		case agent.EventThinking:
			thinking += ev.Text
		}
	}

	if text != "ONE" {
		t.Fatalf("reply text = %q, want %q: reasoning must not leak into the answer", text, "ONE")
	}

	if thinking != "I should say ONE" {
		t.Fatalf("thinking = %q, want the reasoning delta", thinking)
	}
}

// TestServerLauncherReportsActivityFromStream verifies the session's activity comes
// from the state transitions the server sends, not from sampling its status.
// A long tool emits nothing for minutes and is working, so only the server's own
// busy/idle transition separates it from a dead turn.
func TestServerLauncherReportsActivityFromStream(t *testing.T) {
	release := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, r *http.Request) {
		// The prompt stays open until the test ends, like a long tool.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	// The event stream reports the turn's state transitions.
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		for _, status := range []string{"busy", "busy", "idle"} {
			fmt.Fprintf(w, "data: %s\n\n",
				`{"type":"session.status","properties":{"sessionID":"ses_test","status":{"type":"`+status+`"}}}`)

			if flusher != nil {
				flusher.Flush()
			}

			time.Sleep(30 * time.Millisecond)
		}

		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Deferred after srv.Close so it runs first: the blocked prompt returns and
	// the server can shut down instead of waiting on an open connection.
	defer close(release)

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi", WorkDir: "/tmp/wd"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Cancel() }()

	reporter, ok := sess.(agent.ActivityReporter)
	if !ok {
		t.Fatal("the opencode server session must report its activity")
	}

	// The first transition arrives asynchronously, so wait for the stream to
	// report busy before asserting on it.
	busySeen := time.Now().Add(3 * time.Second)
	for time.Now().Before(busySeen) {
		if busy, _ := reporter.Busy(context.Background()); busy {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	if busy, known := reporter.Busy(context.Background()); !known || !busy {
		t.Fatalf("busy=%v known=%v, want true/true while the stream reports busy", busy, known)
	}

	// Then idle, which the stream reports last.
	idleSeen := time.Now().Add(3 * time.Second)
	for time.Now().Before(idleSeen) {
		if busy, _ := reporter.Busy(context.Background()); !busy {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	busy, known := reporter.Busy(context.Background())
	t.Fatalf("busy=%v known=%v, want false once the stream reports idle", busy, known)
}

// TestServerLauncherStopsReportingBusyWhenStreamEnds verifies a lost subscription
// does not leave the turn marked busy forever. The stream is the only source of
// state transitions; once it ends none will arrive, and a turn that stayed busy
// would never reach the idle policy.
func TestServerLauncherStopsReportingBusyWhenStreamEnds(t *testing.T) {
	release := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")

		fmt.Fprint(w, "data: "+`{"type":"session.status","properties":`+
			`{"sessionID":"ses_test","status":{"type":"busy"}}}`+"\n\n")

		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		// End the subscription, as a dropped connection would.
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Deferred after srv.Close so it runs first.
	defer close(release)

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi", WorkDir: "/tmp/wd"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Cancel() }()

	reporter := sess.(agent.ActivityReporter)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if busy, _ := reporter.Busy(context.Background()); !busy {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	busy, known := reporter.Busy(context.Background())
	t.Fatalf("busy=%v known=%v, want false after the stream ended", busy, known)
}

func TestServerLauncherSendsWorkDir(t *testing.T) {
	var got []string
	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Query().Get("directory"))
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ses_test"})
	})
	mux.HandleFunc("/session/ses_test/message", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"parts": []map[string]any{{"type": "text", "text": "ok"}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi", WorkDir: "/tmp/some workdir"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	drain(sess)

	if len(got) != 1 || got[0] != "/tmp/some workdir" {
		t.Fatalf("session directories = %q, want the request workdir", got)
	}
}

func TestServerLauncherError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	ln := opencode.NewServerLauncher(context.Background(), opencode.Config{
		Name: "oc", Binary: "opencode", BaseURL: srv.URL, Auth: cli.Unverified(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	evs := drain(sess)
	if len(evs) != 1 || evs[0].Kind != agent.EventError {
		t.Fatalf("expected one error event, got %+v", evs)
	}
}
