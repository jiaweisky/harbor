package agent

import (
	"context"
	"testing"
)

// TestLineSessionReportsToolGapAsBusy verifies the session turns a parser's
// "waiting on a tool" answer into an activity report. A structured stream is
// silent for a whole command, so without this the executor's idle timer would
// kill a healthy turn.
func TestLineSessionReportsToolGapAsBusy(t *testing.T) {
	s := &lineSession{silence: &stubSilence{silent: true}}

	busy, known := s.Busy(context.Background())
	if !known || !busy {
		t.Fatalf("busy=%v known=%v, want true/true while a tool runs", busy, known)
	}

	s.silence = &stubSilence{silent: false}

	busy, known = s.Busy(context.Background())
	if !known || busy {
		t.Fatalf("busy=%v known=%v, want false/true once no tool is running", busy, known)
	}
}

// TestLineSessionWithoutSilenceIsUnknown verifies a parser that cannot explain
// its gaps is not assumed to be working: the executor's plain idle policy
// applies.
func TestLineSessionWithoutSilenceIsUnknown(t *testing.T) {
	s := &lineSession{}

	if busy, known := s.Busy(context.Background()); known || busy {
		t.Fatalf("busy=%v known=%v, want false/false without a silence reporter", busy, known)
	}
}

// stubSilence is a SilenceReporter with a fixed answer.
type stubSilence struct{ silent bool }

func (s *stubSilence) WorkingSilently() bool { return s.silent }
