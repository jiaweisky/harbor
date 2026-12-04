package parser

import (
	"testing"

	"github.com/jiaweisky/harbor/internal/agent"
)

// TestStreamJSONReportsSilenceOnlyBetweenToolAndResult verifies the parser names
// the one state where a structured stream is legitimately quiet: a tool that has
// started and not yet reported its output. Without this, a long command looks
// exactly like a stalled turn.
func TestStreamJSONReportsSilenceOnlyBetweenToolAndResult(t *testing.T) {
	p := NewStreamJSON()

	if p.WorkingSilently() {
		t.Fatal("a turn that has not started a tool is not working silently")
	}

	parse := func(rec string) {
		if err := p.Parse([]byte(rec), func(agent.Event) {}); err != nil {
			t.Fatalf("parse: %v", err)
		}
	}

	parse(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"sleep 300"}}]}}`)
	if !p.WorkingSilently() {
		t.Fatal("after tool_use the turn is waiting on the tool")
	}

	parse(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"done"}]}}`)
	if p.WorkingSilently() {
		t.Fatal("after the tool result the turn is no longer waiting")
	}
}

// TestStreamJSONSecondToolResetsSilence verifies a later tool re-enters the
// silent state: two tools in one turn each get their own wait.
func TestStreamJSONSecondToolResetsSilence(t *testing.T) {
	p := NewStreamJSON()

	events := func(rec string) {
		_ = p.Parse([]byte(rec), func(agent.Event) {})
	}

	events(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{}}]}}`)
	events(`{"type":"user","message":{"content":[{"type":"tool_result","content":"one"}]}}`)

	if p.WorkingSilently() {
		t.Fatal("first tool finished")
	}

	events(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{}}]}}`)
	if !p.WorkingSilently() {
		t.Fatal("second tool must re-enter the silent state")
	}
}

// TestCodexReportsSilenceBetweenStartAndComplete verifies codex's item bracket is
// read the same way: started is a running tool, completed ends it.
func TestCodexReportsSilenceBetweenStartAndComplete(t *testing.T) {
	p := NewCodex()

	if p.WorkingSilently() {
		t.Fatal("no tool started yet")
	}

	_ = p.Parse([]byte(`{"type":"item.started","item":{"id":"i1","type":"command_execution","command":"sleep 300"}}`),
		func(agent.Event) {})

	if !p.WorkingSilently() {
		t.Fatal("a started command is a running tool")
	}

	_ = p.Parse([]byte(`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"sleep 300"}}`),
		func(agent.Event) {})

	if p.WorkingSilently() {
		t.Fatal("a completed command is no longer running")
	}
}

// TestCodexMessageItemIsNotSilence verifies a text item does not mark the turn as
// running a tool: only a tool's silence is expected.
func TestCodexMessageItemIsNotSilence(t *testing.T) {
	p := NewCodex()

	_ = p.Parse([]byte(`{"type":"item.started","item":{"id":"i1","type":"agent_message","text":"hi"}}`),
		func(agent.Event) {})

	if p.WorkingSilently() {
		t.Fatal("a message item is not a running tool")
	}
}
