package bridge

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/jiaweisky/harbor/internal/agent"
)

// fakeSession is a controllable agent.Session for driving the executor directly.
type fakeSession struct {
	events   chan agent.Event
	canceled chan struct{}
	once     sync.Once
}

func newFakeSession() *fakeSession { return &fakeSession{canceled: make(chan struct{})} }

func (s *fakeSession) Events() <-chan agent.Event              { return s.events }
func (s *fakeSession) Send(context.Context, agent.Input) error { return nil }
func (s *fakeSession) Cancel() error                           { s.once.Do(func() { close(s.canceled) }); return nil }
func (s *fakeSession) Canceled() bool {
	select {
	case <-s.canceled:
		return true
	default:
		return false
	}
}

// TestWatchExecutionStopsCLIOnAbort verifies the server's inactivity abort
// stops the CLI promptly.
func TestWatchExecutionStopsCLIOnAbort(t *testing.T) {
	live := agent.NewLiveSessions()
	e := &CLIExecutor{live: live, metrics: &agentMetrics{}}
	sess := newFakeSession()
	live.Put("t1", sess)
	e.tasks.Store("t1", &taskState{cancel: func() {}})

	ctx, cancel := context.WithCancelCause(context.Background())
	e.watchExecution(ctx, "t1")
	cancel(a2asrv.ErrAgentInactivityTimeout)

	select {
	case <-sess.canceled:
	case <-time.After(time.Second):
		t.Fatal("CLI was not stopped on the inactivity abort")
	}
}

// TestWatchExecutionIgnoresNormalReturn verifies a normal completion (the SDK
// cancels the context with an internal sentinel) does not stop the CLI, so
// resume still works.
func TestWatchExecutionIgnoresNormalReturn(t *testing.T) {
	live := agent.NewLiveSessions()
	e := &CLIExecutor{live: live, metrics: &agentMetrics{}}
	sess := newFakeSession()
	live.Put("t1", sess)
	e.tasks.Store("t1", &taskState{cancel: func() {}})

	ctx, cancel := context.WithCancelCause(context.Background())
	e.watchExecution(ctx, "t1")
	cancel(errors.New("consumer stopped"))

	select {
	case <-sess.canceled:
		t.Fatal("CLI must not be stopped when the request returns normally")
	case <-time.After(100 * time.Millisecond):
	}
}

// busySession is a fakeSession that also reports its own activity, like a
// server-backed session probing its backend.
type busySession struct {
	*fakeSession
	busy  atomic.Bool
	known bool
}

func (s *busySession) Busy(context.Context) (bool, bool) { return s.busy.Load(), s.known }

// TestPumpKeepsHealthyTurnAliveOnIdle verifies a turn that emits nothing but
// reports itself busy is not failed: a long tool is silent on the stream yet very
// much running, and failing it discarded healthy work.
func TestPumpKeepsHealthyTurnAliveOnIdle(t *testing.T) {
	live := agent.NewLiveSessions()
	e := &CLIExecutor{idleTimeout: 40 * time.Millisecond, live: live, metrics: &agentMetrics{}}
	st := &taskState{ctx: context.Background()}

	base := newFakeSession()
	base.events = make(chan agent.Event, 4)

	sess := &busySession{fakeSession: base, known: true}
	sess.busy.Store(true)

	live.Put("t1", sess)

	ec := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}

	var mu sync.Mutex
	var states []a2a.TaskState
	yield := func(ev a2a.Event, _ error) bool {
		if su, ok := ev.(*a2a.TaskStatusUpdateEvent); ok {
			mu.Lock()
			states = append(states, su.Status.State)
			mu.Unlock()
		}

		return true
	}

	done := make(chan struct{})
	go func() { e.pump(st, ec, "t1", sess, yield); close(done) }()

	// Three idle periods pass; the probe keeps resetting the timer.
	time.Sleep(150 * time.Millisecond)
	close(base.events)
	<-done

	mu.Lock()
	defer mu.Unlock()

	for _, state := range states {
		if state == a2a.TaskStateFailed {
			t.Fatalf("a busy turn must not be failed for idleness; states = %v", states)
		}
	}

	if base.Canceled() {
		t.Fatal("a busy turn must not be canceled")
	}
}

// TestPumpFailsIdleTurnWhenBackendNotBusy verifies the probe is a veto, not an
// exemption: a silent turn the backend says is not progressing still fails.
func TestPumpFailsIdleTurnWhenBackendNotBusy(t *testing.T) {
	live := agent.NewLiveSessions()
	e := &CLIExecutor{idleTimeout: 40 * time.Millisecond, live: live, metrics: &agentMetrics{}}
	st := &taskState{ctx: context.Background()}

	base := newFakeSession()
	base.events = make(chan agent.Event, 1)

	sess := &busySession{fakeSession: base, known: true}
	sess.busy.Store(false)

	live.Put("t1", sess)

	ec := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}

	var mu sync.Mutex
	var failed bool
	yield := func(ev a2a.Event, _ error) bool {
		if su, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && su.Status.State == a2a.TaskStateFailed {
			mu.Lock()
			failed = true
			mu.Unlock()
		}

		return true
	}

	done := make(chan struct{})
	go func() { e.pump(st, ec, "t1", sess, yield); close(done) }()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("an idle turn the backend reports as not progressing must fail")
	}

	mu.Lock()
	defer mu.Unlock()

	if !failed {
		t.Fatal("expected a failed state for an idle turn")
	}
}

// TestPumpKeepsTurnAliveWhenProbeCannotAnswer verifies an unanswerable probe is
// not treated as a stall. A status API scoped to one session cannot describe two
// concurrent turns; failing on that killed healthy work.
func TestPumpKeepsTurnAliveWhenProbeCannotAnswer(t *testing.T) {
	live := agent.NewLiveSessions()
	e := &CLIExecutor{idleTimeout: 40 * time.Millisecond, live: live, metrics: &agentMetrics{}}
	st := &taskState{ctx: context.Background()}

	base := newFakeSession()
	base.events = make(chan agent.Event, 4)

	sess := &busySession{fakeSession: base, known: false}
	live.Put("t1", sess)

	ec := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}

	var mu sync.Mutex
	var failed bool
	yield := func(ev a2a.Event, _ error) bool {
		if su, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && su.Status.State == a2a.TaskStateFailed {
			mu.Lock()
			failed = true
			mu.Unlock()
		}

		return true
	}

	done := make(chan struct{})
	go func() { e.pump(st, ec, "t1", sess, yield); close(done) }()

	time.Sleep(150 * time.Millisecond)
	close(base.events)
	<-done

	mu.Lock()
	defer mu.Unlock()

	if failed {
		t.Fatal("an unanswerable probe must not fail the turn for idleness")
	}
}

// TestPumpFailsIdleTurnWithoutProbe verifies backends with no probe at all keep
// the plain idle policy: they never stream progress they could report.
func TestPumpFailsIdleTurnWithoutProbe(t *testing.T) {
	live := agent.NewLiveSessions()
	e := &CLIExecutor{idleTimeout: 40 * time.Millisecond, live: live, metrics: &agentMetrics{}}
	st := &taskState{ctx: context.Background()}

	sess := newFakeSession()
	sess.events = make(chan agent.Event, 1)

	live.Put("t1", sess)

	ec := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}

	var mu sync.Mutex
	var failed bool
	yield := func(ev a2a.Event, _ error) bool {
		if su, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && su.Status.State == a2a.TaskStateFailed {
			mu.Lock()
			failed = true
			mu.Unlock()
		}

		return true
	}

	done := make(chan struct{})
	go func() { e.pump(st, ec, "t1", sess, yield); close(done) }()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a silent turn with no activity probe must fail on idle")
	}

	mu.Lock()
	defer mu.Unlock()

	if !failed {
		t.Fatal("expected a failed state when no probe is available")
	}
}

// TestPumpEmitsKeepaliveWhenSilent verifies a silent CLI produces periodic
// keepalive updates rather than an apparently idle stream.
func TestPumpEmitsKeepaliveWhenSilent(t *testing.T) {
	e := &CLIExecutor{keepalive: 30 * time.Millisecond, metrics: &agentMetrics{}}
	st := &taskState{ctx: context.Background()}
	sess := newFakeSession()
	sess.events = make(chan agent.Event, 1)
	ec := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}

	var mu sync.Mutex
	var got []a2a.Event
	yield := func(ev a2a.Event, _ error) bool {
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
		return true
	}

	done := make(chan struct{})
	go func() { e.pump(st, ec, "t1", sess, yield); close(done) }()
	time.Sleep(120 * time.Millisecond)
	close(sess.events)
	<-done

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range got {
		if su, ok := ev.(*a2a.TaskStatusUpdateEvent); ok &&
			su.Status.Message != nil && su.Status.Message.Metadata[metaKeyKind] == "keepalive" {
			return
		}
	}
	t.Fatalf("no keepalive emitted; events = %v", got)
}
