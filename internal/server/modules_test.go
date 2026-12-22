package server_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

func TestGitHubAndAWSTools(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := "environments:\n  dev: {aws_profile: dev-ro}\n  prod: {github_repos: [acme/app]}\nmodules: {aws: true, github: {enabled: true}}\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, server.Options{Runner: &fakeRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	for tool, risk := range map[string]policy.Risk{
		"gh_workflow_runs": policy.RiskRead, "gh_run_jobs": policy.RiskRead, "gh_job_logs": policy.RiskRead,
		"gh_pr_status": policy.RiskRead, "propose_gh_rerun": policy.RiskWrite,
		"aws_identity": policy.RiskRead, "aws_alarms": policy.RiskRead, "aws_ec2_instances": policy.RiskRead, "aws_logs": policy.RiskRead,
	} {
		if !slices.Contains(srv.Tools, tool) || srv.Risk(tool) != risk {
			t.Errorf("%s: registered %v, risk %s", tool, slices.Contains(srv.Tools, tool), srv.Risk(tool))
		}
	}
}

func TestGCPTools(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("environments:\n  prod: {gcp_project: shop-prod-123}\nmodules: {gcp: true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, server.Options{Runner: &fakeRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"gcp_instances", "gcp_logs"} {
		if !slices.Contains(srv.Tools, tool) || srv.Risk(tool) != policy.RiskRead {
			t.Errorf("%s missing or not read", tool)
		}
	}
}
