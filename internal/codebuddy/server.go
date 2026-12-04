// Package codebuddy integrates codebuddy's HTTP server (`codebuddy --serve`) as
// a long-running A2A backend. Unlike the headless modes, Harbor starts the
// server once and drives its REST "runs" API: a task POSTs a run and reads the
// run's SSE stream, mapping the final message to the artifact. Multi-turn
// continuity is keyed by the run's conversation id, reported as the session id.
package codebuddy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/sandbox"
)

// serverStartTimeout bounds how long to wait for a spawned server to listen.
const serverStartTimeout = 30 * time.Second

// healthTimeout bounds the liveness probe made before a task reuses the cached
// endpoint.
const healthTimeout = 3 * time.Second

// csrfHeader is codebuddy's CSRF guard, required on every /api/v1 request.
const csrfHeader = "X-CodeBuddy-Request"

// Config configures a codebuddy server launcher.
type Config struct {
	Name            string
	Binary          string
	BaseURL         string // connect to an existing server; empty spawns `codebuddy --serve`
	Env             []string
	InheritEnv      bool
	CLIHome         string
	Container       *sandbox.Container
	Runtime         *agent.Runtime
	Auth            agent.Authenticator
	VersionArgs     []string
	VersionOverride string
	// MaxConcurrent caps simultaneous turns. A server-backed CLI runs every turn
	// in one process, so the runner's process semaphore never applies.
	MaxConcurrent int
	// ServerCapacity bounds how many workdir-scoped servers may exist at once.
	// Zero derives it from MaxConcurrent: one server per concurrent turn is the
	// most that can be in use, so that is the natural bound.
	ServerCapacity int
}

// Launcher drives codebuddy through its HTTP server.
type Launcher struct {
	cfg       Config
	runner    *agent.Runner
	lifecycle context.Context
	client    *http.Client
	turns     *agent.TurnLimiter

	// pool keeps one server per working directory. codebuddy reads its working
	// directory from the process, not the request: neither session/new's cwd nor
	// the runs message body carries one. A single shared server would therefore
	// run every context in the directory it was started in, which voids worktree
	// isolation between contexts.
	pool *agent.ServerPool
}

// NewServerLauncher builds a server launcher. lifecycle bounds a spawned server
// process: canceling it stops the server.
func NewServerLauncher(lifecycle context.Context, cfg Config) *Launcher {
	if lifecycle == nil {
		lifecycle = context.Background()
	}

	// The runner's process semaphore bounds processes, so a pool of N servers
	// needs a semaphore of at least N: with the default of one, starting the
	// second directory's server would block until the first exited.
	l := &Launcher{
		cfg:       cfg,
		runner:    agent.NewRunner(serverCapacity(cfg), cfg.InheritEnv, cfg.CLIHome, cfg.Container, cfg.Runtime),
		lifecycle: lifecycle,
		client:    &http.Client{},
		turns:     agent.NewTurnLimiter(cfg.MaxConcurrent),
	}

	l.pool = agent.NewServerPool(agent.PoolConfig{
		Capacity: serverCapacity(cfg),
		Spawn:    l.spawnFor,
		Probe:    l.alive,
		Stop:     func(dir string) { l.runner.Kill(agent.ServerTaskKey(cfg.Name, dir)) },
	})

	return l
}

// serverCapacity is how many workdir-scoped servers the launcher may hold. One
// per possible concurrent turn is the most that can ever be in use at once.
func serverCapacity(cfg Config) int {
	if cfg.ServerCapacity > 0 {
		return cfg.ServerCapacity
	}

	if cfg.MaxConcurrent > 0 {
		return cfg.MaxConcurrent
	}

	return 1
}

func (l *Launcher) Name() string { return l.cfg.Name }

// Capabilities describes the runs-API mode: turn-level output, with permissions
// handled by the CLI's own configuration.
//
// Streaming is StreamTurn, not StreamToken, and that is a property of the API,
// not a setting here. The runs stream's only incremental status is a
// "streaming" message carrying content.chunk, and the server produces one only
// when a model delta has the shape {type:"text_delta"}. Its SDK reports text as
// output_text_delta, so that branch never runs: a turn is delivered as one
// completed message no matter what Harbor asks for, including with
// --include-partial-messages. The token-level transport is the ACP endpoint of
// the same server (server_protocol: acp), which streams agent_message_chunk for
// every token.
func (l *Launcher) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		InputText:     true,
		InputPrompt:   true,
		OutputText:    true,
		Permission:    agent.PermFlagOnly,
		SessionResume: true,
		Streaming:     agent.StreamTurn,
	}
}

func (l *Launcher) Auth() agent.Authenticator { return l.cfg.Auth }

// AuthReady reports the CLI's best-effort authentication status.
func (l *Launcher) AuthReady(ctx context.Context) bool {
	return agent.AuthReadyFor(ctx, l.cfg.Binary, l.runner, l.cfg.Env, l.cfg.Auth)
}

// Probe checks the binary is present/executable and best-effort reads its version.
func (l *Launcher) Probe(ctx context.Context) agent.Info {
	return agent.ProbeBinary(ctx, l.cfg.Name, l.cfg.Binary, l.cfg.VersionArgs, l.cfg.VersionOverride)
}

// Start runs one prompt against the server. The request's session id is used as
// the run's conversation id, so later turns of the same A2A context continue the
// same codebuddy conversation.
func (l *Launcher) Start(ctx context.Context, req *agent.Request) (agent.Session, error) {
	if err := l.turns.Acquire(ctx); err != nil {
		return nil, err
	}

	// A configured server_url is a single endpoint the operator owns: Harbor
	// does not start it per directory, so it is used as-is for every workdir.
	base := strings.TrimRight(l.cfg.BaseURL, "/")

	// release drops the pool lease when the turn ends. With a configured
	// endpoint there is no lease and nothing to release.
	release := func() {}

	if base == "" {
		dir, err := absWorkDir(req.WorkDir)
		if err != nil {
			l.turns.Release()

			return nil, err
		}

		base, release, err = l.pool.Acquire(ctx, dir)
		if err != nil {
			l.turns.Release()

			return nil, err
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	s := &serverSession{ServerSession: agent.NewServerSession(8, cancel)}
	s.keepAlive = release

	go func() {
		defer l.turns.Release()

		s.run(runCtx, l, base, req)
	}()

	return s, nil
}

// absWorkDir returns an absolute working directory, falling back to the process
// working directory when the request carries none. The pool is keyed by this
// value, so "" and "." must not become two servers for the same directory.
func absWorkDir(dir string) (string, error) {
	if dir == "" {
		return os.Getwd()
	}

	return filepath.Abs(dir)
}

// spawn starts a server for dir. codebuddy reads its working directory from the
// process, so the directory is set on the process, not on the request.
func (l *Launcher) spawnFor(ctx context.Context, dir string) (string, error) {
	inv := &agent.Invocation{
		Bin:  l.cfg.Binary,
		Args: []string{"--serve", "--host", "127.0.0.1", "--auth", "none"},
		Dir:  dir,
		Env:  l.cfg.Env,
	}

	key := agent.ServerTaskKey(l.cfg.Name, dir)

	// Drop any earlier instance first: the probe rejected it, so it must not
	// keep a process slot or the port. Kill is a no-op when nothing is running.
	l.runner.Kill(key)

	return agent.SpawnServer(ctx, l.lifecycle, l.runner, key, inv, serverStartTimeout)
}

// alive reports whether the server behind base still answers. A spawned server
// that died or wedged is replaced instead of failing every later task until
// Harbor restarts; a configured BaseURL is never replaced, because Harbor does
// not own that process.
func (l *Launcher) alive(ctx context.Context, base string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base+"/api/v1/health", nil)
	if err != nil {
		return false
	}

	req.Header.Set(csrfHeader, "1")

	resp, err := l.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return false
	}

	var health struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<12)).Decode(&health) != nil {
		return false
	}

	return health.Data.Status == "ok"
}

// runTimeoutSlack keeps codebuddy's own run timer behind Harbor's. Both sides
// bound the same turn, and Harbor must be the one that fires: its deadline ends
// in an A2A timeout, while codebuddy's reaches Harbor as an error message on the
// stream. The slack is the room Harbor needs to notice its deadline first.
const runTimeoutSlack = 30 * time.Second

// runTimeoutHeader overrides codebuddy's per-run timeout, which defaults to 30
// minutes. Without it a task configured for longer than that is cut off by the
// CLI, and a task configured for no limit is still cut off.
const runTimeoutHeader = "x-codebuddy-run-timeout"

// runTimeoutMS returns the run timeout to send codebuddy, in milliseconds.
//
// The value is Harbor's remaining budget plus a little slack, so codebuddy's
// timer never precedes Harbor's. A turn with no deadline sends 0, which disables
// codebuddy's timer: Harbor has no limit there, so the CLI must not impose one.
func runTimeoutMS(ctx context.Context) int64 {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		// The budget is already spent. Still send a deadline rather than 0: 0
		// means "no limit" to codebuddy, which is the opposite of what is meant.
		return 1
	}

	return (remaining + runTimeoutSlack).Milliseconds()
}

// startRun initiates an asynchronous agent run and returns its id.
func (l *Launcher) startRun(ctx context.Context, base, conversationID, prompt string) (string, error) {
	body := map[string]any{
		"id":   newID(),
		"type": "message",
		"source": map[string]any{
			"platform":     "generic",
			"sender":       map[string]any{"id": "harbor", "name": "Harbor"},
			"conversation": map[string]any{"id": conversationID, "type": "direct"},
		},
		"payload": map[string]any{"text": prompt},
	}

	var out struct {
		Data struct {
			RunID string `json:"runId"`
		} `json:"data"`
	}

	header := http.Header{}
	header.Set(runTimeoutHeader, strconv.FormatInt(runTimeoutMS(ctx), 10))

	if err := l.post(ctx, base+"/api/v1/runs", header, body, &out); err != nil {
		return "", err
	}

	if out.Data.RunID == "" {
		return "", errors.New("codebuddy server: run create returned no id")
	}

	return out.Data.RunID, nil
}

// cancelRun asks the server to stop generating for a run.
func (l *Launcher) cancelRun(base, runID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = l.post(ctx, base+"/api/v1/runs/"+runID+"/cancel", nil, map[string]any{}, nil)
}

// post sends a JSON request with the required CSRF header plus any extra headers
// the call needs.
func (l *Launcher) post(ctx context.Context, url string, extra http.Header, body, out any) error {
	header := http.Header{csrfHeader: {"1"}}

	for k, vs := range extra {
		for _, v := range vs {
			header.Add(k, v)
		}
	}

	return agent.PostJSON(ctx, l.client, url, "codebuddy server", header, body, out)
}

// serverSession streams one run's turn over the HTTP API.
type serverSession struct {
	*agent.ServerSession

	streamed atomic.Bool // streaming chunks were seen; the final full text is skipped

	// finished records that the stream reported the run over. It is the only
	// stream status worth keeping: the rest say the run is going, which the run
	// object also reports and does so during a silent tool.
	finished atomic.Bool

	// ref addresses the run for the liveness check that covers the gap the
	// stream leaves. It is published once the run starts and read by the probe
	// on the caller's goroutine, so it is one pointer rather than three fields:
	// a partially written set would send the probe to the wrong run.
	ref atomic.Pointer[runRef]

	// keepAlive releases the workdir's pool lease when the turn ends. The pool
	// must not evict a server with a turn in flight, so the lease is held for
	// exactly as long as the run.
	keepAlive func()
}

// release drops the pool lease. It is idempotent through the pool's own once
// guard, and nil-safe so a configured endpoint needs no lease.
func (s *serverSession) release() {
	if s.keepAlive != nil {
		s.keepAlive()
	}
}

// runRef is where a started run can be asked about: the server, the run id and
// the client to use. It is built once and never modified, so readers need no
// lock.
type runRef struct {
	base  string
	runID string
	http  *http.Client
}

// Busy reports whether the run is still progressing.
//
// The runs stream answers that for every state except one: while a tool runs it
// publishes nothing, because a status is produced from model output and a tool
// produces none. Silence there is ambiguous — a long tool and a run whose process
// died look identical — so the stream alone cannot decide it.
//
// The server does keep the answer elsewhere. A run stays in its task stream map
// for its whole life and is removed only in the finally that also emits the
// completion, so the run object reports whether it is still active without any
// judgement from Harbor. Reading that is not a guess at the state: it is the
// server stating it.
func (s *serverSession) Busy(ctx context.Context) (bool, bool) {
	// The stream reported the run finished: that is the server's own conclusion
	// and nothing needs confirming.
	if s.finished.Load() {
		return false, true
	}

	ref := s.ref.Load()
	if ref == nil {
		return false, false
	}

	// The run has not reported completion, so ask the run object whether the
	// server still holds it. This covers the silence a running tool produces,
	// where the stream carries nothing at all.
	active, err := s.runActive(ctx, ref)
	if err != nil {
		// Not answerable right now; do not turn that into a failure.
		return false, false
	}

	return active, true
}

// runActive asks the server whether the run is still in progress.
func (s *serverSession) runActive(ctx context.Context, ref *runRef) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref.base+"/api/v1/runs/"+ref.runID, nil)
	if err != nil {
		return false, err
	}

	req.Header.Set(csrfHeader, "1")

	resp, err := ref.http.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("codebuddy server: run status: %s", resp.Status)
	}

	var out struct {
		Data struct {
			Active bool `json:"active"`
		} `json:"data"`
	}

	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
		return false, fmt.Errorf("codebuddy server: run status: malformed response")
	}

	return out.Data.Active, nil
}

// messageEvent is the payload of a `message` server-sent event. A streaming
// status carries the reply chunk being generated; a completed status carries
// the full reply text plus a summary of the tool calls the agent made.
type messageEvent struct {
	Status  string `json:"status"`
	Content struct {
		Markdown string `json:"markdown"`
		Chunk    string `json:"chunk"`
	} `json:"content"`
	Agent struct {
		SessionID string           `json:"sessionId"`
		ToolCalls []map[string]any `json:"toolCalls"`
	} `json:"agent"`
}

// run performs one turn: start the run, read its stream, and emit the result.
// It owns the events channel's lifetime.
func (s *serverSession) run(ctx context.Context, l *Launcher, base string, req *agent.Request) {
	defer s.Close()

	// The lease is dropped only after the run is over, so the pool never
	// evicts the server this turn is talking to.
	defer s.release()

	conversationID := req.SessionID
	if conversationID == "" {
		conversationID = newID()
		s.Emit(agent.Event{Kind: agent.EventSession, SessionID: conversationID})
	}

	runID, err := l.startRun(ctx, base, conversationID, req.Prompt)
	if err != nil {
		s.EmitError(ctx, err)
		return
	}

	s.ref.Store(&runRef{base: base, runID: runID, http: l.client})

	s.SetAbort(func() { l.cancelRun(base, runID) })

	sawMessage, err := s.stream(ctx, l, base, runID)
	if err != nil {
		s.EmitError(ctx, err)
		return
	}

	if !sawMessage {
		s.EmitError(ctx, errors.New("codebuddy server: run stream ended without a result"))
		return
	}

	s.Emit(agent.Event{Kind: agent.EventDone})
}

// stream opens the run's SSE stream and emits reply text until the run
// terminates. It reports whether any reply text was seen.
func (s *serverSession) stream(ctx context.Context, l *Launcher, base, runID string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/runs/"+runID+"/stream", nil)
	if err != nil {
		return false, err
	}

	req.Header.Set(csrfHeader, "1")
	req.Header.Set("accept", "text/event-stream")

	resp, err := l.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return false, fmt.Errorf("codebuddy server: stream %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}

	return s.consume(resp.Body)
}

// consume reads the run's event stream, forwarding reply text and stopping at
// the terminal `done` event.
func (s *serverSession) consume(r io.Reader) (bool, error) {
	sawMessage := false

	var handlerErr error
	readErr := agent.ReadSSE(r, func(event, data string) bool {
		sawText, done, err := s.handleEvent(event, data)
		sawMessage = sawMessage || sawText
		if err != nil {
			handlerErr = err
			return false
		}
		return !done
	})

	if handlerErr != nil {
		return sawMessage, handlerErr
	}

	return sawMessage, readErr
}

// handleEvent consumes one server-sent event. It reports whether the event
// carried reply text and whether it terminated the run.
func (s *serverSession) handleEvent(event, data string) (sawText, done bool, err error) {
	switch event {
	case "done":
		return false, true, nil
	case "message":
		var m messageEvent
		if json.Unmarshal([]byte(data), &m) != nil {
			return false, false, nil
		}

		if m.Status == "failed" || m.Status == "error" {
			return false, false, errors.New("codebuddy server: run failed")
		}

		if m.Status == "completed" {
			s.finished.Store(true)
		}

		// Streaming chunks carry the reply incrementally. The current server
		// never produces them (its outbound converter tests for a delta shape its
		// SDK does not emit), so in practice a reply arrives as one completed
		// message; the chunk path is kept because a later codebuddy may fix that
		// converter, and both shapes must then work.
		if m.Content.Chunk != "" {
			s.streamed.Store(true)
			s.Emit(agent.Event{Kind: agent.EventTextDelta, Text: m.Content.Chunk})
		}

		// The completed message carries the full text and the run's tool calls.
		// The full text is skipped when chunks already delivered it, but the tool
		// calls are forwarded either way: a streamed reply must still report what
		// the agent did. Returning early on a chunk used to drop them.
		if !s.streamed.Load() && m.Content.Markdown != "" {
			s.Emit(agent.Event{Kind: agent.EventTextDelta, Text: m.Content.Markdown})
		}

		for _, tc := range m.Agent.ToolCalls {
			name, _ := tc["name"].(string)
			if name == "" {
				name, _ = tc["type"].(string)
			}

			if name == "" {
				name = "tool"
			}

			s.Emit(agent.Event{Kind: agent.EventToolCall, Tool: name, ToolInput: tc})
		}

		return s.streamed.Load() || m.Content.Markdown != "", false, nil
	}

	return false, false, nil
}

// Healthy returns a liveness probe for codebuddy's server: it reports whether
// the process behind base still answers. /api/v1/health is the server's own
// statement that it is up, and it needs only the CSRF header, so it works before
// any run or session exists.
func Healthy(headers http.Header) func(context.Context, string) bool {
	client := &http.Client{}

	return func(ctx context.Context, base string) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/health", nil)
		if err != nil {
			return false
		}

		for k, vs := range headers {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}

		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			return false
		}

		var out struct {
			Data struct {
				Status string `json:"status"`
			} `json:"data"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<12)).Decode(&out) != nil {
			return false
		}

		return out.Data.Status == "ok"
	}
}

// ACPBusy returns a liveness probe for codebuddy's ACP-over-HTTP transport: it
// reads the server's status object, which reports busy while a tool runs and
// names the session it is serving. The transport's event stream is silent then,
// so this is the only way to tell a working turn from a wedged one.
//
// A status for a different session is not evidence about this one, so it answers
// known=false and the caller falls back to its idle policy.
func ACPBusy(headers http.Header) func(context.Context, string, string) (bool, bool) {
	client := &http.Client{}

	return func(ctx context.Context, base, sessionID string) (bool, bool) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/status", nil)
		if err != nil {
			return false, false
		}

		for k, vs := range headers {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}

		resp, err := client.Do(req)
		if err != nil {
			return false, false
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			return false, false
		}

		var out struct {
			Data struct {
				Busy            bool   `json:"busy"`
				ActiveSessionID string `json:"activeSessionId"`
			} `json:"data"`
		}

		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
			return false, false
		}

		// The status object describes one session at a time: the server exposes
		// a single activeSessionId even though it tracks a run state per
		// session. Its busy flag is therefore only evidence about the session it
		// names. For any other session the answer would be "some other session
		// is not running", which says nothing about this turn, so report the
		// probe as inconclusive rather than idle.
		if out.Data.ActiveSessionID != sessionID {
			return false, false
		}

		return out.Data.Busy, true
	}
}

// newID returns a random 128-bit hex id for run message and conversation ids.
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}

	return hex.EncodeToString(b[:])
}
