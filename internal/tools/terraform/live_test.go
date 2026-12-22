//go:build terraform

// The Terraform integration test runs the tools against a real terraform
// (or tofu, with TF_BINARY=tofu) on tests/terraform, a root module of
// built-in terraform_data resources with local state:
//
//	go test -tags terraform ./internal/tools/terraform/
package terraform

import (
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

func liveLab(t *testing.T) (*Tools, *changes.Service, string) {
	t.Helper()
	bin := os.Getenv("TF_BINARY")
	if bin == "" {
		bin = "terraform"
	}
	if _, err := exec.LookPath(bin); err != nil {
		t.Skipf("%s is not installed", bin)
	}
	root := t.TempDir()
	src, err := os.ReadFile("../../../tests/terraform/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "infra")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte("environments:\n  lab: {autonomy: high, terraform_dirs: [infra]}\nmodules: {terraform: true}\nterraform: {binary: " + bin + "}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Root = root
	cfg.Changes.Dir = filepath.Join(root, "state", "changes")
	store, err := changes.OpenStore(cfg.ChangesDir())
	if err != nil {
		t.Fatal(err)
	}
	pol := policy.Default()
	svc := changes.NewService(cfg, pol, store)
	al, _ := audit.New(filepath.Join(root, "audit.jsonl"))
	tk := &toolkit.Toolkit{
		Server: mcp.NewServer(&mcp.Implementation{Name: "t", Version: "v"}, nil), Config: cfg,
		Runner: &executor.Executor{Timeout: 5 * time.Minute}, Audit: al,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Policy: pol, Changes: svc,
	}
	Register(tk)
	return New(tk), svc, dir
}

func items(t *testing.T, tools *Tools) []string {
	t.Helper()
	out, err := tools.StateList(ctx, StateListInput{Env: "lab"})
	if err != nil {
		t.Fatal(err)
	}
	return out.Addresses
}

func TestLiveTerraform(t *testing.T) {
	tools, svc, dir := liveLab(t)

	// A preview changes nothing.
	plan, err := tools.Plan(ctx, PlanInput{Env: "lab"})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.HasChanges || plan.Changes.Create != 2 || !strings.Contains(plan.Plan, "terraform_data.item") {
		t.Fatalf("plan %+v", plan)
	}
	if got := items(t, tools); len(got) != 0 {
		t.Fatalf("a preview created %v", got)
	}

	// Creating is a write: autonomy high approves it, and apply_change runs it.
	p, err := tools.ProposeApply(ctx, ProposeApplyInput{Env: "lab", Reason: "create the items"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != "approved" || p.Risk != "write" {
		t.Fatalf("proposal %+v", p)
	}
	c, err := svc.Apply(ctx, p.ChangeID)
	if err != nil || !strings.Contains(c.Result, "Apply complete") {
		t.Fatalf("apply: %v %+v", err, c)
	}
	if got := items(t, tools); !slices.Equal(got, []string{`terraform_data.item["a"]`, `terraform_data.item["b"]`}) {
		t.Fatalf("state %v", got)
	}
	show, err := tools.StateShow(ctx, StateShowInput{Env: "lab", Address: `terraform_data.item["a"]`})
	if err != nil || !strings.Contains(show.Resource, `"a"`) {
		t.Errorf("state show %+v %v", show, err)
	}

	// Removing one destroys it: destructive, so it waits for a person.
	if err := os.WriteFile(filepath.Join(dir, "terraform.tfvars"), []byte(`names = ["a"]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err = tools.ProposeApply(ctx, ProposeApplyInput{Env: "lab", Reason: "drop item b"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Risk != "destructive" || p.Status != "pending" || p.Changes.Delete != 1 || !strings.Contains(strings.Join(p.Warnings, " "), `terraform_data.item["b"]`) {
		t.Fatalf("destroy proposal %+v", p)
	}
	if _, err := svc.Approve(p.ChangeID, changes.Reviewer{By: "tester"}); err != nil {
		t.Fatal(err)
	}

	// Meanwhile another apply changes the state: the saved plan is stale.
	other, err := tools.ProposeApply(ctx, ProposeApplyInput{Env: "lab", Reason: "same change, applied first", Targets: []string{`terraform_data.item["b"]`}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Approve(other.ChangeID, changes.Reviewer{By: "tester"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Apply(ctx, other.ChangeID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Apply(ctx, p.ChangeID); err == nil || !strings.Contains(err.Error(), "Propose again") {
		t.Errorf("a stale plan must be refused: %v", err)
	}
	if got := items(t, tools); !slices.Equal(got, []string{`terraform_data.item["a"]`}) {
		t.Errorf("state %v", got)
	}

	// Nothing left to do.
	if _, err := tools.ProposeApply(ctx, ProposeApplyInput{Env: "lab", Reason: "again"}); err == nil || !strings.Contains(err.Error(), "no changes") {
		t.Errorf("no-op proposal: %v", err)
	}
}
