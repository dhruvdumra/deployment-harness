package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/bot"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/eval"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/httpapi"
	"github.com/dhruvdumra/deployment-harness/internal/scaffold"
	"github.com/dhruvdumra/deployment-harness/internal/server"
	"github.com/dhruvdumra/deployment-harness/internal/triage"
)

// toolCatalog lists the server's tools for cfg, built against throwaway
// state so nothing is written.
func toolCatalog(cfg *config.Config) ([]scaffold.Tool, error) {
	probe := *cfg
	tmp, err := os.MkdirTemp("", "devops-mcp-tools-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	probe.Audit.Path = filepath.Join(tmp, "audit.jsonl")
	probe.Changes.Dir = filepath.Join(tmp, "changes")
	if probe.PolicyFile == "" && cfg.Path != "" {
		if p, _ := cfg.PolicyPath(); p != "" {
			if _, err := os.Stat(p); err == nil {
				probe.PolicyFile = p
			}
		}
	}
	srv, err := server.New(&probe, server.Options{})
	if err != nil {
		return nil, err
	}
	var tools []scaffold.Tool
	for _, t := range srv.Tools {
		tools = append(tools, scaffold.Tool{Name: t, Risk: srv.Risk(t)})
	}
	return tools, nil
}

// triageRunner builds the read-only agent runner for the project in dir.
func triageRunner(cfg *config.Config, dir string) (*triage.Runner, error) {
	tools, err := toolCatalog(cfg)
	if err != nil {
		return nil, err
	}
	var propose []string
	for _, t := range tools {
		if strings.HasPrefix(t.Name, "propose_") {
			propose = append(propose, scaffold.MCPName(t.Name))
		}
	}
	return &triage.Runner{
		Exec:      &executor.Executor{Timeout: cfg.Triage.Timeout(), MaxCaptureBytes: 8 << 20},
		Command:   cfg.Triage.Command,
		Dir:       dir,
		Timeout:   cfg.Triage.Timeout(),
		ReadTools: scaffold.ReadTools(tools), ProposeTools: propose,
	}, nil
}

func runBot(configPath string) int {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load(configPath)
	if err != nil {
		logger.Error("loading config", "err", err)
		return 1
	}
	dir, _ := os.Getwd()
	runner, err := triageRunner(cfg, dir)
	if err != nil {
		logger.Error("building the triage runner", "err", err)
		return 1
	}
	al, err := audit.New(cfg.AuditPath())
	if err != nil {
		logger.Error("opening the audit log", "err", err)
		return 1
	}
	b := &bot.Bot{Cfg: cfg, Triage: runner, Audit: al, Logger: logger,
		HTTP: &httpapi.Client{Timeout: 30 * time.Second, UserAgent: "devops-mcp-bot/" + version}}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	hs := &http.Server{Addr: cfg.Bot.Listen, Handler: b.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	go b.Run(ctx)
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	logger.Info("devops-mcp bot ready", "listen", cfg.Bot.Listen, "project", dir, "agent", cfg.Triage.Command[0],
		"read_tools", len(runner.ReadTools))
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("serving", "err", err)
		return 1
	}
	return 0
}

func runEval(configPath, dir, run string, out io.Writer) int {
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devops-mcp eval: %v\n", err)
		return 1
	}
	scenarios, err := eval.Load(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devops-mcp eval: %v\n", err)
		return 1
	}
	var filter *regexp.Regexp
	if run != "" {
		if filter, err = regexp.Compile(run); err != nil {
			fmt.Fprintf(os.Stderr, "devops-mcp eval: -run: %v\n", err)
			return 2
		}
	}
	project, _ := os.Getwd()
	runner, err := triageRunner(cfg, project)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devops-mcp eval: %v\n", err)
		return 1
	}
	failed := 0
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, s := range scenarios {
		if filter != nil && !filter.MatchString(s.Name) {
			continue
		}
		if _, ok := cfg.Environments[s.Env]; !ok {
			fmt.Fprintf(tw, "%s\tSKIP\tenv %q is not configured\n", s.Name, s.Env)
			continue
		}
		start := time.Now().UTC().Add(-time.Second)
		answer, err := runner.Run(context.Background(), triage.Request{Prompt: s.Prompt, AllowProposals: s.AllowProposals})
		if err != nil {
			failed++
			fmt.Fprintf(tw, "%s\tERROR\t%v\n", s.Name, err)
			continue
		}
		entries, _, err := audit.Read(cfg.AuditPath(), audit.Query{Since: start, Limit: 1000})
		if err != nil {
			failed++
			fmt.Fprintf(tw, "%s\tERROR\treading the audit log: %v\n", s.Name, err)
			continue
		}
		r := eval.Grade(s, answer, entries)
		status := "PASS"
		if !r.Passed {
			status, failed = "FAIL", failed+1
		}
		fmt.Fprintf(tw, "%s\t%s\t%d tool calls\n", s.Name, status, len(entries))
		for _, c := range r.Checks {
			if !c.OK {
				fmt.Fprintf(tw, "\t  fail\t%s %s\n", c.Name, c.Detail)
			}
		}
		if !r.Passed {
			fmt.Fprintf(tw, "\t  answer\t%s\n", strings.ReplaceAll(clipLine(answer, 300), "\n", " "))
		}
	}
	_ = tw.Flush()
	if failed > 0 {
		fmt.Fprintf(out, "\n%d scenario(s) failed\n", failed)
		return 1
	}
	return 0
}

func clipLine(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
