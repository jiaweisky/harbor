package codebuddy_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/codebuddy"
)

// multiTurnServer serves successive runs, each with its own scripted stream. A
// run beyond the scripts gets an empty stream, which fails the turn, so a test
// cannot silently pass by not reaching its later scripts.
func multiTurnServer(t *testing.T, scripts []func(w http.ResponseWriter)) *httptest.Server {
	t.Helper()

	var n atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"runId":"run-1","status":"accepted"}}`))
	})
	mux.HandleFunc("/api/v1/runs/run-1/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")

		i := int(n.Add(1)) - 1
		if i >= len(scripts) {
			_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))

			return
		}

		scripts[i](w)
	})

	return httptest.NewServer(mux)
}

// TestServerLauncherKeepsTurnsIndependent verifies a streamed turn does not
// contaminate the next one. Each turn is a fresh session, so the "chunks were
// seen" flag must not survive the turn that set it: if it did, a later
// chunk-less reply would have its full text suppressed and arrive empty.
func TestServerLauncherKeepsTurnsIndependent(t *testing.T) {
	srv := multiTurnServer(t, []func(http.ResponseWriter){
		// Turn 1: streamed, with a tool.
		func(w http.ResponseWriter) {
			_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"streaming\",\"content\":{\"chunk\":\"al\"}}\n\n"))
			_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"streaming\",\"content\":{\"chunk\":\"pha\"}}\n\n"))
			_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"completed\",\"content\":{\"markdown\":\"alpha\"}," +
				"\"agent\":{\"toolCalls\":[{\"name\":\"Read\"}]}}\n\n"))
			_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
		},
		// Turn 2: no chunks at all, as the current server behaves.
		func(w http.ResponseWriter) {
			_, _ = w.Write([]byte("event: message\ndata: {\"status\":\"completed\",\"content\":{\"markdown\":\"beta\"}," +
				"\"agent\":{\"toolCalls\":[{\"name\":\"Edit\"}]}}\n\n"))
			_, _ = w.Write([]byte("event: done\ndata: {}\n\n"))
		},
	})
	defer srv.Close()

	ln := codebuddy.NewServerLauncher(context.Background(), codebuddy.Config{Name: "cb", BaseURL: srv.URL})

	turn := func(prompt string) (string, []agent.Event) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		sess, err := ln.Start(ctx, &agent.Request{Prompt: prompt})
		if err != nil {
			t.Fatalf("Start(%s): %v", prompt, err)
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

	text1, tools1 := turn("one")
	if text1 != "alpha" {
		t.Errorf("turn 1 text = %q, want alpha streamed once", text1)
	}

	if len(tools1) != 1 || tools1[0].Tool != "Read" {
		t.Errorf("turn 1 tools = %+v, want one Read", tools1)
	}

	// The regression: turn 1 set streamed, and a session-wide flag would make
	// turn 2 skip its full text and return nothing.
	text2, tools2 := turn("two")
	if text2 != "beta" {
		t.Errorf("turn 2 text = %q, want beta (the full text, since no chunks were sent)", text2)
	}

	if len(tools2) != 1 || tools2[0].Tool != "Edit" {
		t.Errorf("turn 2 tools = %+v, want one Edit", tools2)
	}
}
