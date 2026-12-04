package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/jsonrpc"
	"github.com/jiaweisky/harbor/internal/sandbox"
)

// serveStartTimeout bounds how long to wait for a spawned server to listen.
const serveStartTimeout = 30 * time.Second

// connIDHeader names the ACP connection on every HTTP request.
const connIDHeader = "acp-connection-id"

// HTTPConfig configures an ACP client over a CLI's HTTP/SSE ACP endpoint (for
// example `codebuddy --serve`, which serves ACP at /api/v1/acp). When BaseURL is
// empty the CLI is spawned with Args and its listening URL is read from stdout.
type HTTPConfig struct {
	Name            string
	Binary          string
	Args            []string
	BaseURL         string
	Env             []string
	Headers         http.Header // extra request headers (for example a CSRF header)
	Auth            agent.Authenticator
	InheritEnv      bool
	CLIHome         string
	Container       *sandbox.Container
	Runtime         *agent.Runtime
	VersionArgs     []string
	VersionOverride string
	Lifecycle       context.Context
	// MaxConcurrent caps simultaneous turns. The server process is reused, so
	// the runner's process semaphore never applies and the limit has to be
	// enforced per turn instead.
	MaxConcurrent int
	// Busy reports whether the backend still considers this turn in progress.
	// ACP-over-HTTP servers expose their own status API, and only the CLI's
	// adapter knows its shape; nil means the turn's liveness cannot be checked
	// and the executor falls back to its idle policy.
	Busy func(ctx context.Context, base, sessionID string) (bool, bool)
	// Healthy reports whether the server behind base still answers. It is what
	// keeps a dead server from poisoning every later task: without it the cached
	// endpoint is trusted forever. Only the CLI's adapter knows the health
	// path; nil means the cached endpoint is reused as-is.
	Healthy func(ctx context.Context, base string) bool
	// ServerCapacity, when > 0, keeps one server per working directory instead
	// of one server total. It is required for a CLI whose ACP session ignores
	// cwd (codebuddy): otherwise every context runs in the directory the single
	// server was started in, which voids worktree isolation. A CLI that honours
	// cwd leaves it 0 and keeps the single shared server.
	ServerCapacity int
}

// healthTimeout bounds the liveness probe made before a task reuses the cached
// endpoint.
const healthTimeout = 3 * time.Second

// HTTPLauncher drives a CLI's ACP-over-HTTP endpoint. Unlike the stdio launcher
// it does not stop the CLI per task: the server is spawned once and reused,
// while each task opens its own ACP connection.
type HTTPLauncher struct {
	cfg      HTTPConfig
	runner   *agent.Runner
	endpoint agent.ServerEndpoint
	client   *http.Client
	turns    *agent.TurnLimiter

	// pool keeps one server per working directory. codebuddy's ACP session/new
	// ignores cwd, so a server serves every turn in the directory it was started
	// in; keying the server by workdir is what keeps worktree isolation real.
	// A launcher whose CLI honours cwd uses Capacity 0 (no pooling) and keeps its
	// single shared server.
	pool *agent.ServerPool
}

// NewHTTPLauncher builds an ACP-over-HTTP launcher.
func NewHTTPLauncher(cfg HTTPConfig) *HTTPLauncher {
	if cfg.Lifecycle == nil {
		cfg.Lifecycle = context.Background()
	}

	l := &HTTPLauncher{
		cfg:    cfg,
		runner: agent.NewRunner(cfg.ServerCapacity, cfg.InheritEnv, cfg.CLIHome, cfg.Container, cfg.Runtime),
		client: &http.Client{},
		turns:  agent.NewTurnLimiter(cfg.MaxConcurrent),
	}

	l.pool = agent.NewServerPool(agent.PoolConfig{
		Capacity: cfg.ServerCapacity,
		Spawn:    l.spawnFor,
		Probe:    l.alive,
		Stop:     func(dir string) { l.runner.Kill(agent.ServerTaskKey(cfg.Name, dir)) },
	})

	return l
}

func (l *HTTPLauncher) Name() string              { return l.cfg.Name }
func (l *HTTPLauncher) Auth() agent.Authenticator { return l.cfg.Auth }

// AuthReady reports the CLI's best-effort authentication status.
func (l *HTTPLauncher) AuthReady(ctx context.Context) bool {
	return agent.AuthReadyFor(ctx, l.cfg.Binary, l.runner, l.cfg.Env, l.cfg.Auth)
}

func (l *HTTPLauncher) Capabilities() agent.Capabilities { return acpCapabilities() }

// Probe reports the binary path and version.
func (l *HTTPLauncher) Probe(ctx context.Context) agent.Info {
	return agent.ProbeBinary(ctx, l.cfg.Name, l.cfg.Binary, l.cfg.VersionArgs, l.cfg.VersionOverride)
}

// Start opens an ACP connection and runs one turn against it. The connection
// lives for the turn; the server process is reused across tasks.
func (l *HTTPLauncher) Start(ctx context.Context, req *agent.Request) (agent.Session, error) {
	if err := l.turns.Acquire(ctx); err != nil {
		return nil, err
	}

	raw, releaseEndpoint, err := l.acquireEndpoint(ctx, req)
	if err != nil {
		l.turns.Release()

		return nil, err
	}

	base := acpBase(raw)
	connID, err := l.connect(ctx, base)
	if err != nil {
		l.turns.Release()

		return nil, err
	}

	sess, err := l.establish(ctx, base, connID, req)
	if err != nil {
		l.turns.Release()

		return nil, err
	}

	// Release the slot when the turn ends: kill tears the link down, closing the
	// event channel, so releasing there avoids draining the stream the executor
	// is reading.
	var once sync.Once
	stop := sess.killFn()
	sess.setKill(func() {
		stop()
		releaseEndpoint()
		once.Do(l.turns.Release)
	})

	return sess, nil
}

// acpBase returns the server base URL from a reported or configured ACP
// endpoint. codebuddy's --serve reports the server root, while --acp-transport
// streamable-http reports the endpoint including the /api/v1/acp path; both
// reduce to the same base.
func acpBase(raw string) string {
	return strings.TrimSuffix(strings.TrimRight(raw, "/"), acpPath)
}

// acpPath is the ACP endpoint path under the server base URL.
const acpPath = "/api/v1/acp"

// establish builds the ACP link for one turn: it starts the notification
// subscription, runs the handshake, and dispatches the prompt. On any failure
// the link is torn down.
func (l *HTTPLauncher) establish(ctx context.Context, base, connID string, req *agent.Request) (*session, error) {
	ch := make(chan agent.Event, 16)
	linkCtx, stopLink := context.WithCancel(context.Background())

	var once sync.Once
	stop := func() {
		once.Do(func() {
			stopLink()
			l.disconnect(base, connID)
			close(ch)
		})
	}

	s := &session{events: ch, killFunc: stop}
	w := &postWriter{ctx: linkCtx, client: l.client, url: base + acpPath, connID: connID, headers: l.cfg.Headers}

	c := &conn{Conn: jsonrpc.New(w), s: s}
	w.handle = c.Handle
	s.conn = c
	c.SetHandler(c)
	// Drop events until the handshake completes so a resume's replayed history
	// is not delivered as this turn's output.
	c.setEmit(func(agent.Event) {})

	// The server pushes unsolicited notifications on the subscription stream; it
	// must be established before the handshake so nothing is missed.
	ready := make(chan error, 1)
	go l.readInbound(linkCtx, base, connID, c, stop, ready)
	if err := <-ready; err != nil {
		stop()
		return nil, err
	}

	cwd, err := absWorkDir(req.WorkDir)
	if err != nil {
		stop()
		return nil, err
	}

	sessionID, err := handshakeHTTP(ctx, c, cwd, req.SessionID)
	if err != nil {
		stop()
		return nil, err
	}

	// Wire the liveness probe now that the session id is known: a long tool
	// emits nothing on this stream, so the server's own status is the only way
	// to tell a working turn from a wedged one.
	if l.cfg.Busy != nil {
		s.mu.Lock()
		s.busy = func(ctx context.Context) (bool, bool) {
			return l.cfg.Busy(ctx, base, sessionID)
		}
		s.mu.Unlock()
	}

	c.setEmit(func(e agent.Event) { ch <- e })
	c.emitEvent(agent.Event{Kind: agent.EventSession, SessionID: sessionID})
	s.startPrompt(ctx, sessionID, req.Prompt)

	return s, nil
}

// acquireEndpoint returns the base URL to drive this turn and the function that
// releases it when the turn ends.
//
// With ServerCapacity 0 the launcher keeps one server, as before. With it set,
// the server is chosen by the request's working directory, so contexts in
// different worktrees never share a process.
func (l *HTTPLauncher) acquireEndpoint(ctx context.Context, req *agent.Request) (string, func(), error) {
	if l.cfg.ServerCapacity <= 0 {
		raw, err := l.endpoint.URLProbed(ctx, l.cfg.BaseURL, l.spawn, l.alive)
		if err != nil {
			return "", nil, err
		}

		return raw, func() {}, nil
	}

	dir, err := absWorkDir(req.WorkDir)
	if err != nil {
		return "", nil, err
	}

	return l.pool.Acquire(ctx, dir)
}

// spawnFor starts a server for dir, which codebuddy's ACP session ignores, so
// the directory has to come from the process.
func (l *HTTPLauncher) spawnFor(ctx context.Context, dir string) (string, error) {
	inv := &agent.Invocation{
		Bin:  l.cfg.Binary,
		Args: append([]string(nil), l.cfg.Args...),
		Dir:  dir,
		Env:  append([]string(nil), l.cfg.Env...),
	}

	key := agent.ServerTaskKey(l.cfg.Name, dir)

	// Drop any earlier instance first: the probe rejected it, so it must not
	// keep a process slot or the port. Kill is a no-op when nothing is running.
	l.runner.Kill(key)

	return agent.SpawnServer(ctx, l.cfg.Lifecycle, l.runner, key, inv, serveStartTimeout)
}

// alive reports whether the server behind base still answers, so a server that
// died or wedged is replaced instead of failing every later task until Harbor
// restarts. Without a configured probe there is nothing to ask, and the cached
// endpoint is trusted as before.
func (l *HTTPLauncher) alive(ctx context.Context, base string) bool {
	if l.cfg.Healthy == nil {
		return true
	}

	probeCtx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()

	return l.cfg.Healthy(probeCtx, base)
}

// spawn starts the CLI's HTTP server and returns its base URL.
func (l *HTTPLauncher) spawn(ctx context.Context) (string, error) {
	inv := &agent.Invocation{
		Bin:  l.cfg.Binary,
		Args: append([]string(nil), l.cfg.Args...),
		Env:  append([]string(nil), l.cfg.Env...),
	}

	// Drop any earlier instance first: the probe rejected it, so it must not
	// keep the runner's single slot or the port. Kill is a no-op when nothing is
	// running.
	l.runner.Kill(l.cfg.Name + ":server")

	return agent.SpawnServer(ctx, l.cfg.Lifecycle, l.runner, l.cfg.Name+":server", inv, serveStartTimeout)
}

// connect opens an ACP connection and returns its id.
func (l *HTTPLauncher) connect(ctx context.Context, base string) (string, error) {
	var out struct {
		ConnectionID string `json:"connectionId"`
	}

	url := base + acpPath + "/connect"
	if err := agent.PostJSON(ctx, l.client, url, "acp connect", l.cfg.Headers, map[string]any{}, &out); err != nil {
		return "", err
	}

	if out.ConnectionID == "" {
		return "", errors.New("acp connect: no connection id")
	}

	return out.ConnectionID, nil
}

// disconnect closes the ACP connection.
func (l *HTTPLauncher) disconnect(base, connID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, base+acpPath, nil)
	if err != nil {
		return
	}

	applyHeaders(req, l.cfg.Headers)
	req.Header.Set(connIDHeader, connID)
	resp, err := l.client.Do(req)
	if err != nil {
		return
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// readInbound subscribes to the server's notification stream, reports readiness
// on ready once the subscription is established, then feeds inbound frames into
// the connection until the link is stopped.
func (l *HTTPLauncher) readInbound(ctx context.Context, base, connID string, c *conn, stop func(), ready chan<- error) {
	defer stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+acpPath, nil)
	if err != nil {
		ready <- err
		return
	}

	req.Header.Set("accept", "text/event-stream")
	applyHeaders(req, l.cfg.Headers)
	req.Header.Set(connIDHeader, connID)

	resp, err := l.client.Do(req)
	if err != nil {
		ready <- err
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		ready <- fmt.Errorf("acp subscribe: %s", resp.Status)
		return
	}

	ready <- nil
	feedSSE(resp.Body, c.Handle)
}

// handshakeHTTP runs the ACP setup over HTTP. When resumeID is set it loads that
// session, otherwise it creates a new one.
func handshakeHTTP(ctx context.Context, c *conn, cwd, resumeID string) (string, error) {
	if err := initialize(ctx, c); err != nil {
		return "", err
	}

	if resumeID == "" {
		return openSession(ctx, c, cwd)
	}

	res, err := c.Conn.Request(ctx, "session/load", map[string]any{
		"sessionId": resumeID, "cwd": cwd, "mcpServers": []any{},
	})
	if err != nil {
		return "", fmt.Errorf("acp session/load: %w", err)
	}

	var ns newSessionResponse
	if json.Unmarshal(res, &ns) == nil && ns.SessionID != "" {
		c.setSessionID(ns.SessionID)
		return ns.SessionID, nil
	}

	// session/load need not echo the id; keep the requested one.
	c.setSessionID(resumeID)

	return resumeID, nil
}

// postWriter sends each outbound JSON-RPC frame as an HTTP POST. The command's
// response and its related notifications stream back on the POST reply, which is
// read asynchronously so the write path is not blocked.
type postWriter struct {
	ctx     context.Context
	client  *http.Client
	url     string
	connID  string
	headers http.Header
	handle  func([]byte)
}

func (w *postWriter) Write(p []byte) (int, error) {
	body := bytes.TrimSpace(p)
	req, err := http.NewRequestWithContext(w.ctx, http.MethodPost, w.url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}

	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json, text/event-stream")
	applyHeaders(req, w.headers)
	req.Header.Set(connIDHeader, w.connID)

	resp, err := w.client.Do(req)
	if err != nil {
		return 0, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()

		return 0, fmt.Errorf("acp http: %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}

	go w.readReply(resp.Body)

	return len(p), nil
}

// readReply reads a POST reply's SSE stream and feeds it to the connection.
func (w *postWriter) readReply(body io.ReadCloser) {
	defer func() { _ = body.Close() }()
	feedSSE(body, w.handle)
}

// feedSSE delivers each JSON payload of an SSE stream to handle.
func feedSSE(r io.Reader, handle func([]byte)) {
	_ = agent.ReadSSE(r, func(_, data string) bool {
		handle([]byte(data))
		return true
	})
}

// applyHeaders adds every header entry to req.
func applyHeaders(req *http.Request, h http.Header) {
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
}
