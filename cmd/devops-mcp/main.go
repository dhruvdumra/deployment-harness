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
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

// version is set at build time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

func main() {
	configPath := flag.String("config", "", "path to config.yaml (default: $"+config.EnvVar+" or "+config.DefaultPath+")")
	check := flag.Bool("check", false, "validate the config and policy, show what each environment allows, check kubectl contexts, then exit")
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
	code := 0
	fmt.Printf("devops-mcp %s\n\n", version)
	fmt.Printf("config   %s\n", cfg.Path)
	if srv.Policy.Path != "" {
		fmt.Printf("policy   %s\n", srv.Policy.Path)
	} else {
		fmt.Printf("policy   built-in default (no policy.yaml next to the config)\n")
	}
	fmt.Printf("changes  %s (change_ttl %s)\n", srv.Changes.Store().Dir(), srv.Policy.ChangeTTL)
	fmt.Printf("audit    %s\n", srv.AuditPath)

	fmt.Println("\ntools")
	byRisk := map[policy.Risk][]string{}
	for _, t := range srv.Tools {
		byRisk[srv.Risk(t)] = append(byRisk[srv.Risk(t)], t)
	}
	for _, r := range []policy.Risk{policy.RiskRead, policy.RiskWrite, policy.RiskDestructive, policy.RiskNone} {
		if len(byRisk[r]) > 0 {
			label := string(r)
			if r == policy.RiskNone {
				label = "changes"
			}
			fmt.Printf("  %-12s %s\n", label, strings.Join(byRisk[r], ", "))
		}
	}
	for _, p := range srv.Policy.UnmatchedPatterns(srv.Tools) {
		fmt.Printf("  note: policy pattern %q matches no tool (a module that is disabled or not built yet)\n", p)
	}

	var have []string
	if cfg.Modules.K8s {
		ex := &executor.Executor{Timeout: 15 * time.Second}
		res, err := ex.Run(context.Background(), []string{"kubectl", "config", "get-contexts", "--output=name"}, executor.Options{})
		switch {
		case err != nil:
			fmt.Printf("\nkubectl: %v\n", err)
			code = 1
		case !res.OK():
			fmt.Printf("\nkubectl config get-contexts failed: %s\n", strings.TrimSpace(res.Stderr))
			code = 1
		default:
			have = strings.Fields(res.Stdout)
		}
	}

	fmt.Println("\nenvironments (what the policy does with each kind of tool call)")
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  ENV\tAUTONOMY\tREAD\tWRITE\tDESTRUCTIVE\tCONTEXT\tWRITE CONTEXT\tKUBECTL")
	for _, name := range cfg.EnvNames() {
		env := cfg.Environments[name]
		rule := srv.Policy.Rules[string(env.Autonomy)]
		status := "ok"
		if cfg.Modules.K8s && have != nil {
			switch {
			case env.K8sContext == "":
				status = "no k8s_context"
			case env.Kubeconfig != "":
				status = "own kubeconfig (not checked)"
			default:
				var missing []string
				for _, c := range []string{env.K8sContext, env.WriteContext()} {
					if !slices.Contains(have, c) && !slices.Contains(missing, c) {
						missing = append(missing, c)
					}
				}
				if len(missing) > 0 {
					status, code = "MISSING "+strings.Join(missing, ", "), 1
				}
			}
		}
		write := env.WriteContext()
		if write == env.K8sContext {
			write = "(same)"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, env.Autonomy,
			rule.Read, rule.Write, rule.Destructive, env.K8sContext, write, status)
	}
	_ = tw.Flush()

	if len(srv.Policy.DenyAlways) > 0 {
		fmt.Println("\ndenied in every environment")
		for _, d := range srv.Policy.DenyAlways {
			risks := "write, destructive"
			if len(d.Risks) > 0 {
				var rs []string
				for _, r := range d.Risks {
					rs = append(rs, string(r))
				}
				risks = strings.Join(rs, ", ")
			}
			fmt.Printf("  %s (%s): %s\n", d, risks, d.Reason)
		}
	}
	if code != 0 {
		fmt.Println("\nProblems found: fix the config or your kubeconfig, then run -check again.")
	}
	return code
}
