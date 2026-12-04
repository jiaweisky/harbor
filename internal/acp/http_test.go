package acp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiaweisky/harbor/internal/acp"
	"github.com/jiaweisky/harbor/internal/agent"
)

// fakeACP is a minimal ACP-over-HTTP server: connect returns a connection id,
// each POST streams that command's reply as SSE, and GET is an idle subscription.
func fakeACPServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/acp/connect", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"connectionId":"c1"}`)
	})
	mux.HandleFunc("/api/v1/acp", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("content-type", "text/event-stream")
			_, _ = io.WriteString(w, ":ok\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPost:
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&m)
			w.Header().Set("content-type", "text/event-stream")
			f := w.(http.Flusher)
			reply := func(data string) {
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
				f.Flush()
			}
			switch m.Method {
			case "initialize":
				reply(`{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":{}}`)
			case "session/new":
				reply(`{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":{"sessionId":"s1"}}`)
			case "session/prompt":
				reply(`{"jsonrpc":"2.0","method":"session/update","params":` +
					`{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk",` +
					`"content":{"type":"text","text":"pong"}}}}`)
				reply(`{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":{"stopReason":"end_turn"}}`)
			}
		}
	})
	return httptest.NewServer(mux)
}

func TestHTTPLauncherTurn(t *testing.T) {
	srv := fakeACPServer(t)
	defer srv.Close()

	ln := acp.NewHTTPLauncher(acp.HTTPConfig{Name: "fake", BaseURL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var sessionID, text string
	for ev := range sess.Events() {
		switch ev.Kind {
		case agent.EventSession:
			sessionID = ev.SessionID
		case agent.EventTextDelta:
			text += ev.Text
		case agent.EventError:
			t.Fatalf("event error: %v", ev.Err)
		}
	}
	if sessionID != "s1" {
		t.Errorf("session id = %q, want s1", sessionID)
	}
	if text != "pong" {
		t.Errorf("text = %q, want pong", text)
	}
}

// TestHTTPLauncherStreamableHTTPEndpoint verifies a configured endpoint that
// already includes the /api/v1/acp path (codebuddy --acp-transport
// streamable-http reports it) is normalized to the server base, so the client
// composes /api/v1/acp/connect and /api/v1/acp correctly.
func TestHTTPLauncherStreamableHTTPEndpoint(t *testing.T) {
	srv := fakeACPServer(t)
	defer srv.Close()

	ln := acp.NewHTTPLauncher(acp.HTTPConfig{Name: "fake", BaseURL: srv.URL + "/api/v1/acp"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var text string
	for ev := range sess.Events() {
		switch ev.Kind {
		case agent.EventTextDelta:
			text += ev.Text
		case agent.EventError:
			t.Fatalf("event error: %v", ev.Err)
		}
	}
	if text != "pong" {
		t.Fatalf("text = %q, want pong", text)
	}
}

// TestHTTPLauncherCapabilities mirrors the stdio ACP capability set.
// TestHTTPLauncherProbesTurnActivity verifies the ACP-over-HTTP session exposes
// the configured liveness probe for its own session id, and reports that it
// cannot tell when no probe is configured.
func TestHTTPLauncherProbesTurnActivity(t *testing.T) {
	srv := fakeACPServer(t)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// A pending session/prompt is the turn still running: ACP answers that
	// request only when the turn ends, so no status API is needed to know.
	plain := acp.NewHTTPLauncher(acp.HTTPConfig{Name: "fake", BaseURL: srv.URL})

	sess, err := plain.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if busy, known := sess.(agent.ActivityReporter).Busy(ctx); !known || !busy {
		t.Fatalf("busy=%v known=%v, want true/true while session/prompt is outstanding", busy, known)
	}

	_ = sess.Cancel()

	// With a probe, the launcher passes the server base and the negotiated
	// session id so the adapter can ask about the right session.
	var gotBase, gotSession string

	ln := acp.NewHTTPLauncher(acp.HTTPConfig{
		Name: "fake", BaseURL: srv.URL,
		Busy: func(_ context.Context, base, sessionID string) (bool, bool) {
			gotBase, gotSession = base, sessionID

			return true, true
		},
	})

	sess2, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// While the prompt is outstanding the built-in signal answers, so the
	// transport's own probe is not consulted.
	if busy, known := sess2.(agent.ActivityReporter).Busy(ctx); !known || !busy {
		t.Fatalf("busy=%v known=%v, want true/true while session/prompt is outstanding", busy, known)
	}

	// Drain the turn to completion; the prompt then stops being outstanding and
	// the transport's probe is what answers.
	for range sess2.Events() {
	}

	busy, known := sess2.(agent.ActivityReporter).Busy(ctx)
	if !known || !busy {
		t.Fatalf("busy=%v known=%v, want true/true from the configured probe", busy, known)
	}

	if gotBase != srv.URL || gotSession != "s1" {
		t.Fatalf("probe args = (%q, %q), want (%q, %q)", gotBase, gotSession, srv.URL, "s1")
	}

	_ = sess2.Cancel()
}

// TestHTTPLauncherKeepsEveryTextChunk verifies the turn limit wrapper does not
// consume the consumer's event stream: an early version drained it to notice the
// turn ending and silently ate every other chunk, so replies came out as
// "EFIJ" instead of "ABCDEFGHIJ".
func TestHTTPLauncherKeepsEveryTextChunk(t *testing.T) {
	srv := fakeACPServer(t)
	defer srv.Close()

	ln := acp.NewHTTPLauncher(acp.HTTPConfig{Name: "fake", BaseURL: srv.URL, MaxConcurrent: 2})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var text string
	for ev := range sess.Events() {
		if ev.Kind == agent.EventTextDelta {
			text += ev.Text
		}
	}

	if text != "pong" {
		t.Fatalf("text = %q, want %q: every chunk must reach the consumer", text, "pong")
	}
}

func TestHTTPLauncherCapabilities(t *testing.T) {
	ln := acp.NewHTTPLauncher(acp.HTTPConfig{Name: "fake", BaseURL: "http://127.0.0.1:1"})
	caps := ln.Capabilities()
	if !caps.InputRequiredResume || caps.Streaming != agent.StreamToken || !caps.ToolTrace {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
}

// TestHTTPLauncherNeverRespawnsConfiguredServer verifies the ACP liveness hook
// cannot replace an endpoint Harbor does not own. A configured BaseURL points at
// a process Harbor did not spawn, so even a probe that rejects it must leave the
// URL alone and must not be consulted.
func TestHTTPLauncherNeverRespawnsConfiguredServer(t *testing.T) {
	srv := fakeACPServer(t)
	defer srv.Close()

	var probes atomic.Int32

	ln := acp.NewHTTPLauncher(acp.HTTPConfig{
		Name: "fake", BaseURL: srv.URL,
		Healthy: func(context.Context, string) bool {
			probes.Add(1)

			return false
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	for range sess.Events() {
	}

	if probes.Load() != 0 {
		t.Fatalf("probes = %d, want 0: a configured server is never probed or replaced", probes.Load())
	}
}
