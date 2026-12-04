package codebuddy_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/codebuddy"
)

// streamServer serves one run whose stream is produced by write.
func streamServer(t *testing.T, write func(w http.ResponseWriter)) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"runId":"run-1","status":"accepted"}}`))
	})
	mux.HandleFunc("/api/v1/runs/run-1/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		write(w)
	})

	return httptest.NewServer(mux)
}

// drainTurn starts one turn and returns the reply text and the tool calls it
// reported.
func drainTurn(t *testing.T, srv *httptest.Server) (string, []agent.Event) {
	t.Helper()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{Name: "cb", BaseURL: srv.URL})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := ln.Start(ctx, &agent.Request{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var text string

	var tools []agent.Event

	for ev := range sess.Events() {
		switch ev.Kind {
		case agent.EventTextDelta:
			text += ev.Text
		case agent.EventToolCall:
			tools = append(tools, ev)
		case agent.EventError:
			t.Fatalf("event error: %v", ev.Err)
		}
	}

	return text, tools
}

// TestServerLauncherStreamsWhenServerSendsChunks covers the shape a fixed
// codebuddy would produce: incremental chunks followed by a completed message.
// The reply must appear once (chunks win over the full text) and the completed
// message's tool calls must still be reported. An earlier version returned as
// soon as it saw a chunk, which would silently drop every tool call the moment
// codebuddy started streaming.
func TestServerLauncherStreamsWhenServerSendsChunks(t *testing.T) {
	srv := streamServer(t, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"streaming\",\"content\":{\"chunk\":\"he\"}}\n\n"))
		_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"streaming\",\"content\":{\"chunk\":\"llo\"}}\n\n"))
		_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"completed\",\"content\":{\"markdown\":\"hello\"}," +
			"\"agent\":{\"toolCalls\":[{\"name\":\"Bash\",\"command\":\"ls\"}]}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	})
	defer srv.Close()

	text, tools := drainTurn(t, srv)

	if text != "hello" {
		t.Errorf("text = %q, want hello once", text)
	}

	if len(tools) != 1 || tools[0].Tool != "Bash" {
		t.Fatalf("tool calls = %+v, want one Bash", tools)
	}
}

// TestServerLauncherReportsToolCallsWithoutChunks covers what the current server
// actually sends: no chunks, one completed message with the text and the tools.
func TestServerLauncherReportsToolCallsWithoutChunks(t *testing.T) {
	srv := streamServer(t, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"completed\",\"content\":{\"markdown\":\"hello\"}," +
			"\"agent\":{\"toolCalls\":[{\"name\":\"Bash\"},{\"type\":\"Edit\"}]}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
	})
	defer srv.Close()

	text, tools := drainTurn(t, srv)

	if text != "hello" {
		t.Errorf("text = %q, want hello", text)
	}

	if len(tools) != 2 || tools[0].Tool != "Bash" || tools[1].Tool != "Edit" {
		t.Fatalf("tool calls = %+v, want Bash and Edit", tools)
	}
}
