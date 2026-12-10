// Command devops-mcp is an MCP server exposing safe, structured DevOps tools.
//
// It speaks MCP over stdio and is meant to be launched by an MCP client such as
// Claude Code (see .mcp.json). Run with -check to validate the configuration.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

// version is set at build time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

func main() {
	configPath := flag.String("config", "", "path to config.yaml (default: $"+config.EnvVar+" or "+config.DefaultPath+")")
	check := flag.Bool("check", false, "validate the config, list the tools and check kubectl contexts, then exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	// stdout carries the MCP protocol: logs must go to stderr.
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("loading config", "err", err)
		os.Exit(1)
	}
	srv, err := server.New(cfg, server.Options{Version: version, Logger: logger})
	if err != nil {
		logger.Error("starting server", "err", err)
		os.Exit(1)
	}

	if *check {
		os.Exit(runCheck(cfg, srv))
	}

	logger.Info("devops-mcp ready", "version", version, "config", cfg.Path,
		"envs", cfg.EnvNames(), "tools", srv.Tools, "audit", srv.AuditPath)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.MCP.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// runCheck prints a human-readable report and returns the exit code.
func runCheck(cfg *config.Config, srv *server.Server) int {
	fmt.Printf("devops-mcp %s\n", version)
	fmt.Printf("config:  %s\n", cfg.Path)
	fmt.Printf("audit:   %s\n", srv.AuditPath)
	fmt.Printf("tools:   %s\n", strings.Join(srv.Tools, ", "))
	if !cfg.Modules.K8s {
		fmt.Println("k8s module disabled; nothing else to check")
		return 0
	}

	ex := &executor.Executor{Timeout: 15 * time.Second}
	res, err := ex.Run(context.Background(), []string{"kubectl", "config", "get-contexts", "--output=name"}, executor.Options{})
	if err != nil {
		fmt.Printf("kubectl: %v\n", err)
		return 1
	}
	if !res.OK() {
		fmt.Printf("kubectl config get-contexts failed: %s\n", strings.TrimSpace(res.Stderr))
		return 1
	}
	have := strings.Fields(res.Stdout)
	code := 0
	fmt.Println("environments:")
	for _, name := range cfg.EnvNames() {
		env := cfg.Environments[name]
		status := "ok"
		switch {
		case env.K8sContext == "":
			status = "no k8s_context"
		case env.Kubeconfig != "":
			status = "uses its own kubeconfig (not checked)"
		case !slices.Contains(have, env.K8sContext):
			status, code = "MISSING context (not in kubeconfig)", 1
		}
		fmt.Printf("  %-10s context=%-16s autonomy=%-6s %s\n", name, env.K8sContext, env.Autonomy, status)
	}
	return code
}
