package bridge

import (
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// TestTextSinkFinalizeCollapsesParts verifies the finished artifact carries every
// flushed fragment as one part. Clients join parts with a newline rather than
// concatenating them, so one part per flush turns a token stream into text with a
// newline at every token boundary.
func TestTextSinkFinalizeCollapsesParts(t *testing.T) {
	ec := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}

	var events []a2a.Event
	sink := newTextSink(ec, func(ev a2a.Event) bool {
		events = append(events, ev)
		return true
	})

	// Three flushes under the byte threshold, as a slow token stream produces.
	for _, chunk := range []string{"deploy", "_dev", "_status"} {
		if !sink.Write(chunk) {
			t.Fatal("Write reported a gone consumer")
		}

		if !sink.Flush() {
			t.Fatal("Flush reported a gone consumer")
		}
	}

	if !sink.Finalize() {
		t.Fatal("Finalize reported a gone consumer")
	}

	if len(events) != 4 {
		t.Fatalf("events = %d, want 3 flushes + 1 finalize", len(events))
	}

	last, ok := events[len(events)-1].(*a2a.TaskArtifactUpdateEvent)
	if !ok {
		t.Fatalf("last event type %T, want *a2a.TaskArtifactUpdateEvent", events[len(events)-1])
	}

	if last.Append {
		t.Error("Append = true; the final event must replace the fragments, not extend them")
	}

	if !last.LastChunk {
		t.Error("LastChunk = false; the final event must close the artifact")
	}

	parts := last.Artifact.Parts
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want 1", len(parts))
	}

	if got, want := parts[0].Text(), "deploy_dev_status"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// TestTextSinkFinalizeNoText verifies a task that produced no text emits no
// artifact replacement, so a terminal status without content stays quiet.
func TestTextSinkFinalizeNoText(t *testing.T) {
	ec := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}

	emitted := 0
	sink := newTextSink(ec, func(a2a.Event) bool {
		emitted++
		return true
	})

	if !sink.Finalize() {
		t.Fatal("Finalize reported a gone consumer")
	}

	if emitted != 0 {
		t.Fatalf("emitted = %d, want 0", emitted)
	}
}
