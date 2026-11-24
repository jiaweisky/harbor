package bridge

import (
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	// flushInterval bounds how long buffered text may wait before being emitted.
	flushInterval = 80 * time.Millisecond
	// flushBytes bounds how much text accumulates before being emitted.
	flushBytes = 1024
)

// textSink buffers text deltas and emits them as a single artifact, appending
// later flushes to the same artifact id. It rate-limits emissions to avoid
// flooding a streaming client.
type textSink struct {
	ec         *a2asrv.ExecutorContext
	artifactID a2a.ArtifactID
	buf        strings.Builder // unflushed text
	all        strings.Builder // every text written, for post-run extraction
	emit       func(a2a.Event) bool
}

func newTextSink(ec *a2asrv.ExecutorContext, emit func(a2a.Event) bool) *textSink {
	return &textSink{ec: ec, emit: emit}
}

// Write appends text, flushing once the buffer reaches flushBytes. It returns
// false when the consumer has gone away.
func (s *textSink) Write(text string) bool {
	s.buf.WriteString(text)
	s.all.WriteString(text)

	if s.buf.Len() < flushBytes {
		return true
	}

	return s.Flush()
}

// Text returns all text written so far, flushed or not.
func (s *textSink) Text() string { return s.all.String() }

// Flush emits any buffered text. It returns false when the consumer is gone.
func (s *textSink) Flush() bool {
	if s.buf.Len() == 0 {
		return true
	}

	text := s.buf.String()
	s.buf.Reset()

	return s.emit(s.event(text))
}

// Finalize replaces the artifact with a single part holding every text written,
// flagged as the last chunk. Streaming clients have already rendered the flushed
// fragments; a client reading the finished task sees one part instead of one per
// flush, which matters because parts are separate content blocks that a client
// joins with a newline rather than concatenating. It returns false when the
// consumer is gone.
func (s *textSink) Finalize() bool {
	if s.artifactID == "" {
		return true
	}

	text := s.all.String()
	if text == "" {
		return true
	}

	evt := a2a.NewArtifactUpdateEvent(s.ec, s.artifactID, a2a.NewTextPart(text))
	evt.Append = false
	evt.LastChunk = true

	return s.emit(evt)
}

// event builds the artifact event for this chunk, starting a new artifact on
// the first flush and appending to it thereafter.
func (s *textSink) event(text string) a2a.Event {
	if s.artifactID == "" {
		evt := a2a.NewArtifactEvent(s.ec, a2a.NewTextPart(text))
		if evt.Artifact != nil {
			s.artifactID = evt.Artifact.ID
		}

		return evt
	}

	return a2a.NewArtifactUpdateEvent(s.ec, s.artifactID, a2a.NewTextPart(text))
}
