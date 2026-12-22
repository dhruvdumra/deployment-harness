//go:build github

// The GitHub integration test reads a real repository's Actions runs, jobs
// and logs: in CI, this repository's own, with the workflow's read-only
// token.
//
//	GH_REPO=owner/name GH_TOKEN_FILE=path go test -tags github ./internal/tools/github/
package github

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/httpapi"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

func TestLiveGitHub(t *testing.T) {
	repo, tok := os.Getenv("GH_REPO"), os.Getenv("GH_TOKEN_FILE")
	if repo == "" || tok == "" {
		t.Skip("set GH_REPO and GH_TOKEN_FILE")
	}
	cfg, err := config.Parse([]byte("environments:\n  ci: {github_repos: [" + repo + "]}\nmodules: {github: {enabled: true, bearer_token_file: " + tok + "}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	al, _ := audit.New(filepath.Join(t.TempDir(), "a.jsonl"))
	tk := &toolkit.Toolkit{Server: mcp.NewServer(&mcp.Implementation{Name: "t", Version: "v"}, nil), Config: cfg,
		HTTP: &httpapi.Client{UserAgent: "devops-mcp-test"}, Audit: al, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	tools := New(tk)

	runs, err := tools.Runs(ctx, RunsInput{Env: "ci", Workflow: "ci.yml", Status: "completed", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs.Runs) == 0 {
		t.Fatal("no completed ci.yml runs")
	}
	jobs, err := tools.Jobs(ctx, JobsInput{Env: "ci", RunID: runs.Runs[0].ID})
	if err != nil || len(jobs.Jobs) == 0 {
		t.Fatalf("jobs %+v %v", jobs, err)
	}
	// The log download redirects to a signed URL: this checks the redirect
	// rules accept GitHub's real log hosts.
	logs, err := tools.Logs(ctx, LogsInput{Env: "ci", JobID: jobs.Jobs[0].ID, Tail: 20})
	if err != nil {
		t.Fatal(err)
	}
	if logs.LineCount == 0 {
		t.Errorf("empty log: %+v", logs)
	}
	t.Logf("run %d: %d jobs, %d log lines from job %q", runs.Runs[0].ID, len(jobs.Jobs), logs.TotalLines, jobs.Jobs[0].Name)
}
