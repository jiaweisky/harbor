// Package acp integrates a coding-agent CLI that speaks the Agent Client
// Protocol (ACP) over newline-delimited JSON-RPC on its stdin/stdout.
//
// Harbor acts as the ACP client: it starts the CLI, drives a single prompt turn
// (`initialize` -> `session/new` -> `session/prompt`), streams the agent's
// `session/update` notifications as normalized events, and bridges
// `session/request_permission` to an A2A input-required pause. The process is
// stopped once the turn ends, so one A2A task maps to one ACP session lifetime.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/jsonrpc"
	"github.com/jiaweisky/harbor/internal/sandbox"
)

// protocolVersion is the ACP protocol version Harbor speaks.
const protocolVersion = 1

// Config configures an ACP launcher.
type Config struct {
	Name            string
	Binary          string
	Args            []string
	Env             []string // extra environment entries ("K=V"), on top of the inherited/allowlisted base
	Auth            agent.Authenticator
	MaxConcurrent   int
	InheritEnv      bool
	CLIHome         string
	Container       *sandbox.Container
	Runtime         *agent.Runtime
	VersionArgs     []string
	VersionOverride string
}

// Launcher drives a CLI in its ACP mode.
type Launcher struct {
	cfg    Config
	runner *agent.Runner
}

// NewLauncher builds an ACP launcher. The CLI is invoked with Args, which must
// select ACP mode (for example `opencode acp`).
func NewLauncher(cfg Config) *Launcher {
	return &Launcher{
		cfg:    cfg,
		runner: agent.NewRunner(cfg.MaxConcurrent, cfg.InheritEnv, cfg.CLIHome, cfg.Container, cfg.Runtime),
	}
}

func (l *Launcher) Name() string { return l.cfg.Name }

func (l *Launcher) Auth() agent.Authenticator { return l.cfg.Auth }

// AuthReady reports the CLI's best-effort authentication status.
func (l *Launcher) AuthReady(ctx context.Context) bool {
	return agent.AuthReadyFor(ctx, l.cfg.Binary, l.runner, l.cfg.Env, l.cfg.Auth)
}

// Capabilities describes an ACP agent: token streaming, tool traces, and native
// interaction through permission requests, which resume within the turn.
func (l *Launcher) Capabilities() agent.Capabilities { return acpCapabilities() }

// acpCapabilities is the capability set shared by the stdio and HTTP ACP
// transports.
func acpCapabilities() agent.Capabilities {
	return agent.Capabilities{
		InputText:           true,
		InputFile:           true,
		InputPrompt:         true,
		OutputText:          true,
		ToolTrace:           true,
		Permission:          agent.PermInteractive,
		InputRequiredResume: true,
		Streaming:           agent.StreamToken,
	}
}

// Probe reports the binary path and version.
func (l *Launcher) Probe(ctx context.Context) agent.Info {
	return agent.ProbeBinary(ctx, l.cfg.Name, l.cfg.Binary, l.cfg.VersionArgs, l.cfg.VersionOverride)
}

// Start launches the CLI and completes the ACP handshake. The first prompt is
// dispatched asynchronously; its events are delivered on the returned Session.
func (l *Launcher) Start(ctx context.Context, req *agent.Request) (agent.Session, error) {
	cwd, err := absWorkDir(req.WorkDir)
	if err != nil {
		return nil, err
	}

	taskID := agent.TaskIDFrom(ctx)
	inv := &agent.Invocation{
		Bin:           l.cfg.Binary,
		Args:          append([]string(nil), l.cfg.Args...),
		Dir:           cwd,
		Env:           append([]string(nil), l.cfg.Env...),
		KeepStdinOpen: true,
	}

	d := &dispatcher{}
	events, err := l.runner.Start(ctx, taskID, inv, d)
	if err != nil {
		return nil, err
	}

	s := &session{events: events, killFunc: func() { l.runner.Kill(taskID) }}
	c := &conn{Conn: jsonrpc.New(l.runner.Stdin(taskID)), s: s}
	s.conn = c
	c.SetHandler(c)
	d.setConn(c)

	sessionID, err := handshake(ctx, c, cwd, req.SessionID)
	if err != nil {
		_ = s.Cancel()
		return nil, err
	}
	// Report the session id so the executor can continue it in a later task.
	c.emitEvent(agent.Event{Kind: agent.EventSession, SessionID: sessionID})
	s.startPrompt(ctx, sessionID, req.Prompt)

	return s, nil
}

// absWorkDir returns an absolute working directory, falling back to the process
// working directory when the request carries none.
func absWorkDir(dir string) (string, error) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}

		dir = wd
	}

	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("acp: working directory must be absolute: %q", dir)
	}

	return dir, nil
}

// initialize performs the ACP initialize handshake.
func initialize(ctx context.Context, c *conn) error {
	if _, err := c.Conn.Request(ctx, "initialize", map[string]any{
		"protocolVersion":    protocolVersion,
		"clientCapabilities": map[string]any{},
	}); err != nil {
		return fmt.Errorf("acp initialize: %w", err)
	}

	return nil
}

// openSession creates a new ACP session and returns its id.
func openSession(ctx context.Context, c *conn, cwd string) (string, error) {
	res, err := c.Conn.Request(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	if err != nil {
		return "", fmt.Errorf("acp session/new: %w", err)
	}

	var ns newSessionResponse
	if json.Unmarshal(res, &ns) != nil || ns.SessionID == "" {
		return "", fmt.Errorf("acp session/new: missing session id")
	}
	c.setSessionID(ns.SessionID)

	return ns.SessionID, nil
}

// handshake runs the ACP setup sequence for the stdio transport and returns the
// session id: a load of resumeID when set (cross-task continuity), otherwise a
// new session. If the CLI cannot load the session, a fresh one is created so the
// task still runs (continuity is lost).
func handshake(ctx context.Context, c *conn, cwd, resumeID string) (string, error) {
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
		return openSession(ctx, c, cwd)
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

// session is one ACP prompt turn backed by a live CLI process.
type session struct {
	conn         *conn
	events       <-chan agent.Event
	killFunc     func()
	canceled     bool
	cancelPrompt context.CancelFunc
	mu           sync.Mutex
	permIDs      []json.RawMessage // permission requests awaiting an answer, oldest first

	// busy probes the backend for the turn's liveness, when the transport can.
	// ACP-over-HTTP servers expose a status API; the stdio transport has no
	// out-of-band channel to ask, so its probe is nil.
	busy func(ctx context.Context) (bool, bool)

	// prompting is true from the moment session/prompt is sent until its
	// response arrives. ACP answers that request only when the turn ends, so a
	// pending prompt *is* the turn still running: no sampling and no threshold
	// is involved, and it covers a long tool, which sends no notifications while
	// it runs.
	prompting atomic.Bool
}

func (s *session) Events() <-chan agent.Event { return s.events }

// killFn returns the teardown installed for the link. The launcher wraps it to
// release its concurrency slot, and the prompt goroutine may call it at the same
// moment a Cancel does, so both go through the lock.
func (s *session) killFn() func() {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.killFunc
}

// setKill installs the teardown that ends the link.
func (s *session) setKill(kill func()) {
	s.mu.Lock()
	s.killFunc = kill
	s.mu.Unlock()
}

// stopLink tears the link down once. Reading and calling under one lock keeps a
// concurrent replacement from sending the call to a stale closure.
func (s *session) stopLink() {
	s.mu.Lock()
	kill := s.killFunc
	s.mu.Unlock()

	if kill != nil {
		kill()
	}
}

// Busy reports whether the turn is still progressing.
//
// A pending session/prompt answers it directly: ACP replies to that request only
// when the turn ends, so while the request is outstanding the turn is running,
// whether it is streaming, silent in a tool, or waiting for a permission answer.
// That is the protocol's own statement, not an inference from silence.
//
// A transport that can also query its server may refine the answer; the built-in
// signal wins while it says the turn is running, because a pending request is
// stronger evidence than any sampled object.
func (s *session) Busy(ctx context.Context) (bool, bool) {
	if s.prompting.Load() {
		return true, true
	}

	// No prompt outstanding means the turn is over, and the event stream will
	// close on its own. That is not an idle *stall*, so it is reported as
	// unknown rather than idle: claiming idle here would fail a turn that is
	// merely finishing.
	s.mu.Lock()
	busy := s.busy
	s.mu.Unlock()

	if busy == nil {
		return false, false
	}

	return busy(ctx)
}

// Send answers the oldest pending permission request. The answer is an ACP
// permission option id; an empty answer cancels the request.
func (s *session) Send(_ context.Context, in agent.Input) error {
	s.mu.Lock()

	if len(s.permIDs) == 0 {
		s.mu.Unlock()
		return agent.ErrUnsupported
	}

	id := s.permIDs[0]
	s.permIDs = s.permIDs[1:]
	s.mu.Unlock()

	outcome := map[string]any{"outcome": "cancelled"}
	if in.Answer != "" {
		outcome = map[string]any{"outcome": "selected", "optionId": in.Answer}
	}

	return s.conn.Respond(id, map[string]any{"outcome": outcome})
}

func (s *session) Cancel() error {
	s.mu.Lock()
	s.canceled = true
	cancel := s.cancelPrompt
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	if sid := s.conn.sessionID(); sid != "" {
		_ = s.conn.Notify("session/cancel", map[string]any{"sessionId": sid})
	}

	s.stopLink()

	return nil
}

func (s *session) Canceled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.canceled
}

// startPrompt sends the prompt and, when the turn ends, stops the process so the
// event channel closes and the task completes.
func (s *session) startPrompt(ctx context.Context, sessionID, prompt string) {
	params := map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]any{{"type": "text", "text": prompt}},
	}
	promptCtx, cancel := context.WithCancel(ctx)

	s.mu.Lock()
	s.cancelPrompt = cancel
	s.mu.Unlock()

	// The turn is running until the prompt request is answered.
	s.prompting.Store(true)

	go func() {
		defer cancel()
		defer s.prompting.Store(false)

		res, err := s.conn.Conn.Request(promptCtx, "session/prompt", params)
		if err != nil {
			if s.Canceled() || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return
			}

			s.conn.emitEvent(agent.Event{Kind: agent.EventError, Err: err})
			return
		}

		var pr promptResponse
		_ = json.Unmarshal(res, &pr)
		if u := pr.usage(); u != nil {
			s.conn.emitEvent(agent.Event{Kind: agent.EventUsage, Usage: u})
		}

		// Clear the flag before the link closes. Closing the channel is what
		// tells the consumer the turn is over; if the flag outlived it even for
		// a moment, a consumer that saw the close could still be told the turn
		// was prompting, and the executor would keep a finished turn alive.
		s.prompting.Store(false)
		s.stopLink()
	}()
}

// onPermission records a permission request and surfaces it as an event.
func (s *session) onPermission(id json.RawMessage, p permissionParams) {
	s.mu.Lock()
	s.permIDs = append(s.permIDs, id)
	s.mu.Unlock()

	s.conn.emitEvent(agent.Event{
		Kind:      agent.EventPermissionRequest,
		Text:      permissionText(p),
		Tool:      agent.FirstNonEmpty(p.ToolCall.Kind, p.ToolCall.Title),
		ToolInput: permissionInput(p),
		Interaction: &agent.Interaction{
			Kind:    agent.InteractionPermission,
			Action:  agent.FirstNonEmpty(p.ToolCall.Kind, p.ToolCall.Title),
			Target:  p.ToolCall.Title,
			Options: permissionOptionIDs(p.Options),
			Resume:  true,
		},
	})
}

// dispatcher routes each stdout record to the connection. It implements
// agent.Parser.
type dispatcher struct {
	mu sync.Mutex
	c  *conn
}

func (d *dispatcher) setConn(c *conn) {
	d.mu.Lock()
	d.c = c
	d.mu.Unlock()
}

func (d *dispatcher) Parse(rec []byte, out func(agent.Event)) error {
	d.mu.Lock()
	c := d.c
	d.mu.Unlock()

	if c != nil {
		c.setEmit(out)
		c.Handle(rec)
	}

	return nil
}

func (d *dispatcher) Flush(func(agent.Event)) error { return nil }

// conn is the JSON-RPC peer over the CLI's stdin/stdout. The transport is
// shared; this type owns the session state and event forwarding.
type conn struct {
	*jsonrpc.Conn
	mu     sync.Mutex
	emit   func(agent.Event)
	s      *session
	sessID string
}

// setEmit installs the event sink. It may be swapped mid-session (for example to
// discard a resume's replayed history until the handshake completes).
func (c *conn) setEmit(emit func(agent.Event)) {
	c.mu.Lock()
	c.emit = emit
	c.mu.Unlock()
}

func (c *conn) setSessionID(id string) {
	c.mu.Lock()
	c.sessID = id
	c.mu.Unlock()
}

func (c *conn) sessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.sessID
}

// emitEvent forwards a normalized event to the session's event channel.
func (c *conn) emitEvent(ev agent.Event) {
	c.mu.Lock()
	emit := c.emit
	c.mu.Unlock()

	if emit != nil {
		emit(ev)
	}
}

// Notification routes a server notification (a streaming session update).
func (c *conn) Notification(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}

	var p sessionUpdateParams
	if json.Unmarshal(params, &p) != nil {
		return
	}

	if kind, ok := chunkEvent[p.Update.SessionUpdate]; ok {
		if t := p.Update.contentText(); t != "" {
			c.emitEvent(agent.Event{Kind: kind, Text: t})
		}
		return
	}

	switch p.Update.SessionUpdate {
	case "tool_call":
		c.emitEvent(agent.Event{Kind: agent.EventToolCall,
			Tool: agent.FirstNonEmpty(p.Update.Title, p.Update.Kind),
			Text: p.Update.contentSummary(), ToolInput: p.Update.RawInput})
	case "tool_call_update":
		// Only a finished tool call is a result; in-progress updates would be
		// misleading. The finished update's rawInput carries the modification
		// payload (for a Write tool, the full file content and path), so it is
		// forwarded alongside the content text.
		if p.Update.Status == "completed" || p.Update.Status == "failed" {
			c.emitEvent(agent.Event{Kind: agent.EventToolResult,
				Text: p.Update.contentSummary(), ToolInput: p.Update.RawInput})
		}
	case "plan":
		if text := p.Update.planText(); text != "" {
			c.emitEvent(agent.Event{Kind: agent.EventThinking, Text: text})
		}
	}
}

// Request answers a server-initiated request.
func (c *conn) Request(id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "session/request_permission":
		var p permissionParams
		if json.Unmarshal(params, &p) != nil {
			_ = c.RespondError(id, codeInvalidParams, "invalid params")
			return
		}

		c.s.onPermission(id, p)
	default:
		// fs/* and terminal/* are not advertised, so the agent must not call
		// them; answer with a method-not-found error for a clean failure.
		_ = c.RespondError(id, codeMethodNotFound, "method not found: "+method)
	}
}

// chunkEvent maps streaming text updates to their normalized event kind.
var chunkEvent = map[string]agent.EventKind{
	"agent_message_chunk": agent.EventTextDelta,
	"agent_thought_chunk": agent.EventThinking,
}

// JSON-RPC error codes used in responses to the agent.
const (
	codeInvalidParams  = -32602
	codeMethodNotFound = -32601
)

type newSessionResponse struct {
	SessionID string `json:"sessionId"`
}

type promptResponse struct {
	Usage *usageEntry `json:"usage"`
}

func (p promptResponse) usage() *agent.Usage {
	if p.Usage == nil {
		return nil
	}
	return &agent.Usage{InputTokens: p.Usage.InputTokens, OutputTokens: p.Usage.OutputTokens}
}

type usageEntry struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
}

type sessionUpdateParams struct {
	Update sessionUpdate `json:"update"`
}

type sessionUpdate struct {
	SessionUpdate string         `json:"sessionUpdate"`
	Content       *content       `json:"-"` // single block (streaming chunks)
	Blocks        []content      `json:"-"` // block array (tool_call, tool_call_update)
	Title         string         `json:"title"`
	Kind          string         `json:"kind"`
	Status        string         `json:"status"`
	ToolCallID    string         `json:"toolCallId"`
	RawInput      map[string]any `json:"rawInput"`
	Entries       []planEntry    `json:"entries"` // plan updates
}

// UnmarshalJSON decodes the common fields and the content field, which is a
// single object on streaming chunks but an array of blocks on tool calls.
func (u *sessionUpdate) UnmarshalJSON(data []byte) error {
	var raw struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		Title         string          `json:"title"`
		Kind          string          `json:"kind"`
		Status        string          `json:"status"`
		ToolCallID    string          `json:"toolCallId"`
		RawInput      map[string]any  `json:"rawInput"`
		Entries       []planEntry     `json:"entries"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	u.SessionUpdate = raw.SessionUpdate
	u.Title = raw.Title
	u.Kind = raw.Kind
	u.Status = raw.Status
	u.ToolCallID = raw.ToolCallID
	u.RawInput = raw.RawInput
	u.Entries = raw.Entries

	if len(raw.Content) > 0 {
		var one content
		if json.Unmarshal(raw.Content, &one) == nil && one.Type != "" {
			u.Content = &one
		}
		var many []content
		if json.Unmarshal(raw.Content, &many) == nil && len(many) > 0 {
			u.Blocks = many
		}
	}
	return nil
}

// contentText returns the text of a single-block content field.
func (u sessionUpdate) contentText() string {
	if u.Content == nil || u.Content.Type != "text" {
		return ""
	}
	return u.Content.Text
}

// contentSummary joins the text of all content blocks, which is where edit
// tools surface the diff of what they changed.
func (u sessionUpdate) contentSummary() string {
	parts := make([]string, 0, len(u.Blocks)+1)
	if t := u.contentText(); t != "" {
		parts = append(parts, t)
	}
	for _, b := range u.Blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// planText renders the agent's plan entries as one status line per entry.
func (u sessionUpdate) planText() string {
	if len(u.Entries) == 0 {
		return ""
	}
	lines := make([]string, 0, len(u.Entries))
	for _, e := range u.Entries {
		if e.Content != "" {
			lines = append(lines, fmt.Sprintf("[%s] %s", e.Status, e.Content))
		}
	}
	return strings.Join(lines, "\n")
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// planEntry is one row of a plan update.
type planEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

type permissionParams struct {
	ToolCall toolCallUpdate     `json:"toolCall"`
	Options  []permissionOption `json:"options"`
}

type toolCallUpdate struct {
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
}

type permissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
}

// permissionText renders a human-readable prompt listing the option ids the
// client must echo back to answer.
func permissionText(p permissionParams) string {
	var b strings.Builder

	b.WriteString("permission required")
	if t := agent.FirstNonEmpty(p.ToolCall.Title, p.ToolCall.Kind); t != "" {
		b.WriteString(": ")
		b.WriteString(t)
	}

	if labels := optionLabels(p.Options); len(labels) > 0 {
		b.WriteString(" (reply with one of: ")
		b.WriteString(strings.Join(labels, ", "))
		b.WriteString(")")
	}

	return b.String()
}

// permissionInput exposes the option ids and the tool call for programmatic use.
func permissionInput(p permissionParams) map[string]any {
	return map[string]any{
		"toolCallId": p.ToolCall.ToolCallID,
		"options":    permissionOptionIDs(p.Options),
	}
}

// usableOptions drops options without an id, which the client cannot choose.
func usableOptions(options []permissionOption) []permissionOption {
	usable := make([]permissionOption, 0, len(options))
	for _, o := range options {
		if o.OptionID != "" {
			usable = append(usable, o)
		}
	}

	return usable
}

func permissionOptionIDs(options []permissionOption) []string {
	usable := usableOptions(options)
	ids := make([]string, len(usable))
	for i, o := range usable {
		ids[i] = o.OptionID
	}

	return ids
}

// optionLabels renders each option as "id" or "id (name)".
func optionLabels(options []permissionOption) []string {
	usable := usableOptions(options)
	labels := make([]string, len(usable))
	for i, o := range usable {
		labels[i] = o.OptionID
		if o.Name != "" {
			labels[i] = o.OptionID + " (" + o.Name + ")"
		}
	}

	return labels
}
