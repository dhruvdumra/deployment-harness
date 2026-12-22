// Command devops-mcp is an MCP server exposing safe, structured DevOps tools,
// and the Claude Code hook that keeps the agent's own shell away from
// infrastructure.
//
//	devops-mcp [serve] [-config path]   run the MCP server on stdio (what .mcp.json launches)
//	devops-mcp check [-config path]     validate the config and show what each environment allows
//	devops-mcp guard [-config path]     PreToolUse hook: read a tool call on stdin, block unsafe ones
//	devops-mcp version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/guard"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

// version is set at build time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

const usage = `devops-mcp: safe, structured DevOps tools for AI agents, over MCP.

Usage:
  devops-mcp [serve] [-config path]   run the MCP server on stdio (MCP clients launch this)
  devops-mcp check [-config path]     validate the config and policy, show what each
                                      environment allows, and check the agent's guardrails
  devops-mcp guard [-config path]     Claude Code PreToolUse hook: reads a tool call on
                                      stdin and blocks infrastructure CLIs, devops-approve,
                                      and writes to the change store
  devops-mcp init [flags]             set up a project: .mcp.json, Claude Code settings,
                                      the guard hook and the triage subagent
  devops-mcp bot [-config path]       serve Alertmanager webhooks and a Slack /devops command,
                                      investigate read-only, and post the reports to Slack
  devops-mcp eval [flags]             run the evals in evals/ with the triage agent and
                                      grade them (-dir, -run)
  devops-mcp version

The config path defaults to $DEVOPS_CONFIG, then ./config/config.yaml, then
~/.config/devops-mcp/config.yaml.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	cmd := "serve"
	if len(args) > 0 {
		switch args[0] {
		case "serve", "check", "guard", "init", "bot", "eval", "version":
			cmd, args = args[0], args[1:]
		case "help", "-h", "-help", "--help":
			fmt.Print(usage)
			return 0
		}
	}
	fs := flag.NewFlagSet("devops-mcp "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", "", "path to config.yaml")
	// Flags kept from before subcommands existed.
	checkFlag := fs.Bool("check", false, "same as `devops-mcp check`")
	versionFlag := fs.Bool("version", false, "same as `devops-mcp version`")
	var initOpts initOptions
	if cmd == "init" {
		initOpts.register(fs)
	}
	var evalDir, evalRun string
	if cmd == "eval" {
		fs.StringVar(&evalDir, "dir", "evals", "the directory of scenario files")
		fs.StringVar(&evalRun, "run", "", "only scenarios whose name matches this regular expression")
	}
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "devops-mcp %s: %v\n\n%s", cmd, err, usage)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "devops-mcp %s: unexpected argument %q\n\n%s", cmd, fs.Arg(0), usage)
		return 2
	}
	switch {
	case *versionFlag || cmd == "version":
		fmt.Println(version)
		return 0
	case *checkFlag:
		cmd = "check"
	}

	switch cmd {
	case "guard":
		home, _ := os.UserHomeDir()
		h := &guard.Hook{ConfigPath: *configPath, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv, Home: home}
		return h.Run()
	case "init":
		initOpts.config = *configPath
		return runInit(initOpts, os.Stdout, os.Stderr)
	case "bot":
		return runBot(*configPath)
	case "eval":
		return runEval(*configPath, evalDir, evalRun, os.Stdout)
	}

	// stdout carries the MCP protocol: logs must go to stderr.
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("loading config", "err", err)
		return 1
	}
	srv, err := server.New(cfg, server.Options{Version: version, Logger: logger})
	if err != nil {
		logger.Error("starting server", "err", err)
		return 1
	}
	if cmd == "check" {
		return runCheck(cfg, srv)
	}

	logger.Info("devops-mcp ready", "version", version, "config", cfg.Path,
		"envs", cfg.EnvNames(), "tools", srv.Tools, "audit", srv.AuditPath)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.MCP.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("server stopped", "err", err)
		return 1
	}
	return 0
}
