package integration

import (
	"net/http"
	"path/filepath"

	"github.com/jiaweisky/harbor/internal/acp"
	"github.com/jiaweisky/harbor/internal/agent"
	"github.com/jiaweisky/harbor/internal/cli"
	"github.com/jiaweisky/harbor/internal/codebuddy"
	"github.com/jiaweisky/harbor/internal/codex"
	"github.com/jiaweisky/harbor/internal/core"
	"github.com/jiaweisky/harbor/internal/opencode"
)

// init registers the built-in dedicated adapters. Two integrations are built by
// New's built-in switch with no per-CLI code: stream-json (spawn the CLI, feed
// its stdin, read its stdout) and exec (one-shot runs from arg templates). The
// dedicated adapters cover the integrations that need per-CLI protocol code —
// ACP sessions and each CLI's HTTP server API — and return cli.ErrUnhandled for
// stream-json and exec. A CLI therefore needs an entry here only when it
// supports acp or server; one whose integrations are all stream-json or exec
// has none (claude supports stream-json alone). External CLIs register their
// builder with cli.AttachBuilder (known binary) or cli.Register (new binary)
// from their own package's init, without editing this file.
func init() {
	cli.AttachBuilder("opencode", buildOpencode)
	cli.AttachBuilder("codebuddy", buildCodebuddy)
	cli.AttachBuilder("codex", buildCodex)
}

// buildOpencode builds the dedicated launchers for the opencode CLI: ACP over
// stdio and its HTTP server.
func buildOpencode(ac core.AgentSpec, opts cli.Options) (agent.Launcher, error) {
	switch ac.Integration {
	case core.IntegrationACP:
		return acp.NewLauncher(acp.Config{
			Name: ac.ID, Binary: ac.Binary, Args: ac.Args, Env: envSlice(ac.Env),
			Auth: authenticator(ac), MaxConcurrent: ac.Limits.MaxConcurrent,
			InheritEnv: opts.InheritEnv, CLIHome: opts.CLIHome, Container: opts.Container, Runtime: opts.Runtime,
			VersionArgs: profileVersionArgs(ac), VersionOverride: ac.CLIVersion,
		}), nil
	case core.IntegrationServer:
		return opencode.NewServerLauncher(opts.Ctx, opencode.Config{
			Name: ac.ID, Binary: ac.Binary, BaseURL: ac.ServerURL,
			Env: envSlice(ac.Env), InheritEnv: opts.InheritEnv, CLIHome: opts.CLIHome,
			Container: opts.Container, Runtime: opts.Runtime, Auth: authenticator(ac),
			VersionArgs: profileVersionArgs(ac), VersionOverride: ac.CLIVersion,
			MaxConcurrent: ac.Limits.MaxConcurrent,
		}), nil
	default:
		return nil, cli.ErrUnhandled
	}
}

// defaultCodebuddyProtocol is the server_protocol used when an agent names none.
//
// It is ACP over HTTP rather than the runs API. Both drive the same codebuddy
// server, but the runs API delivers a reply as one completed message: its only
// incremental status is a chunk, emitted solely for a model delta shaped
// {type:"text_delta"}, while codebuddy's SDK reports text as output_text_delta,
// so that branch never runs. The ACP endpoint streams every token. ACP also
// reports tool calls and permission requests as they happen instead of
// summarizing them at the end, which is what a client needs to show progress.
func codebuddyServerProtocol(ac core.AgentSpec) core.ServerProtocol {
	if ac.ServerProtocol == "" {
		return core.ServerProtocolACP
	}

	return ac.ServerProtocol
}

// buildCodebuddy builds the dedicated launchers for the codebuddy CLI: ACP over
// stdio, the HTTP API server, and ACP over HTTP (--serve or the standalone
// streamable-http transport).
func buildCodebuddy(ac core.AgentSpec, opts cli.Options) (agent.Launcher, error) {
	switch ac.Integration {
	case core.IntegrationACP:
		return acp.NewLauncher(acp.Config{
			Name: ac.ID, Binary: ac.Binary, Args: ac.Args, Env: envSlice(ac.Env),
			Auth: authenticator(ac), MaxConcurrent: ac.Limits.MaxConcurrent,
			InheritEnv: opts.InheritEnv, CLIHome: opts.CLIHome, Container: opts.Container, Runtime: opts.Runtime,
			VersionArgs: profileVersionArgs(ac), VersionOverride: ac.CLIVersion,
		}), nil
	case core.IntegrationServer:
		protocol := codebuddyServerProtocol(ac)
		if protocol == core.ServerProtocolACP ||
			protocol == core.ServerProtocolACPStreamableHTTP {
			// Both protocols expose the same ACP-over-HTTP endpoint; they differ
			// only in how the server is started.
			args := []string{"--serve", "--host", "127.0.0.1", "--auth", "none"}
			if protocol == core.ServerProtocolACPStreamableHTTP {
				args = []string{"--acp", "--acp-transport", "streamable-http"}
			}

			cfg := acp.HTTPConfig{
				Name: ac.ID, Binary: ac.Binary, Args: args, BaseURL: ac.ServerURL,
				Env:     envSlice(ac.Env),
				Headers: http.Header{"X-CodeBuddy-Request": {"1"}},
				Auth:    authenticator(ac), InheritEnv: opts.InheritEnv, CLIHome: opts.CLIHome,
				Container: opts.Container, Runtime: opts.Runtime, VersionArgs: profileVersionArgs(ac),
				VersionOverride: ac.CLIVersion, Lifecycle: opts.Ctx,
				MaxConcurrent: ac.Limits.MaxConcurrent,
			}
			// ACP-over-HTTP runs over codebuddy's server, so its status API can
			// report whether the turn is still progressing.
			if filepath.Base(ac.Binary) == "codebuddy" {
				headers := http.Header{"X-CodeBuddy-Request": {"1"}}
				cfg.Busy = codebuddy.ACPBusy(headers)
				cfg.Healthy = codebuddy.Healthy(headers)
				// codebuddy's session/new ignores cwd, so its server has to be
				// per workdir or every context would run in one tree.
				cfg.ServerCapacity = serverCapacity(ac.Limits.MaxConcurrent)
			}

			return acp.NewHTTPLauncher(cfg), nil
		}
		return codebuddy.NewServerLauncher(opts.Ctx, codebuddy.Config{
			Name: ac.ID, Binary: ac.Binary, BaseURL: ac.ServerURL,
			Env: envSlice(ac.Env), InheritEnv: opts.InheritEnv, CLIHome: opts.CLIHome,
			Container: opts.Container, Runtime: opts.Runtime, Auth: authenticator(ac),
			VersionArgs: profileVersionArgs(ac), VersionOverride: ac.CLIVersion,
			MaxConcurrent:  ac.Limits.MaxConcurrent,
			ServerCapacity: serverCapacity(ac.Limits.MaxConcurrent),
		}), nil
	default:
		return nil, cli.ErrUnhandled
	}
}

// buildCodex builds the dedicated app-server launcher for the codex CLI.
func buildCodex(ac core.AgentSpec, opts cli.Options) (agent.Launcher, error) {
	if ac.Integration != core.IntegrationServer {
		return nil, cli.ErrUnhandled
	}

	return codex.NewServerLauncher(opts.Ctx, codex.Config{
		Name: ac.ID, Binary: ac.Binary,
		Env: envSlice(ac.Env), InheritEnv: opts.InheritEnv, CLIHome: opts.CLIHome,
		Container: opts.Container, Runtime: opts.Runtime, Auth: authenticator(ac),
		VersionArgs: profileVersionArgs(ac), VersionOverride: ac.CLIVersion,
		MaxConcurrent: ac.Limits.MaxConcurrent,
	}), nil
}

// serverCapacity is how many workdir-scoped servers an agent may hold. One per
// possible concurrent turn is the most that can be in use at once.
func serverCapacity(maxConcurrent int) int {
	if maxConcurrent > 0 {
		return maxConcurrent
	}

	return 1
}

// profileVersionArgs returns the version flag(s) for a known CLI, for the
// dedicated launchers to probe with.
func profileVersionArgs(ac core.AgentSpec) []string {
	if p, ok := cli.Lookup(ac.Binary); ok {
		return p.VersionArgs
	}

	return nil
}
