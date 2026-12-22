package gcp

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

type fakeGcloud struct {
	argv   []string
	env    []string
	stdout string
	calls  int
}

func (f *fakeGcloud) Run(_ context.Context, argv []string, opts executor.Options) (*executor.Result, error) {
	f.argv, f.env = argv, opts.Env
	f.calls++
	return &executor.Result{Stdout: f.stdout}, nil
}

func newTools(t *testing.T, f *fakeGcloud) *Tools {
	t.Helper()
	cfg, err := config.Parse([]byte(`
environments:
  prod: {gcp_project: shop-prod-123, gcp_configuration: prod-ro}
  dev:  {}
modules: {gcp: true}
limits: {max_log_lines: 40}
`))
	if err != nil {
		t.Fatal(err)
	}
	al, _ := audit.New(filepath.Join(t.TempDir(), "a.jsonl"))
	tk := &toolkit.Toolkit{Server: mcp.NewServer(&mcp.Implementation{Name: "t", Version: "v"}, nil), Config: cfg, Runner: f,
		Audit: al, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	Register(tk)
	return New(tk)
}

var ctx = context.Background()

func TestInstances(t *testing.T) {
	f := &fakeGcloud{stdout: `[{"name":"web-1","zone":"https://www.googleapis.com/compute/v1/projects/p/zones/europe-west1-b",
		"status":"TERMINATED","machineType":"https://x/machineTypes/e2-small","networkInterfaces":[{"networkIP":"10.0.0.5"}]}]`}
	tools := newTools(t, f)
	out, err := tools.Instances(ctx, InstancesInput{Env: "prod", Prefix: "web-", Status: "TERMINATED"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Count != 1 || out.Instances[0].Zone != "europe-west1-b" || out.Instances[0].MachineType != "e2-small" || out.Instances[0].InternalIP != "10.0.0.5" {
		t.Errorf("out %+v", out)
	}
	for _, want := range []string{"gcloud", "compute", "--project=shop-prod-123", "--format=json", "--filter=name~^web- AND status=TERMINATED"} {
		if !slices.Contains(f.argv, want) {
			t.Errorf("argv %v lacks %s", f.argv, want)
		}
	}
	if !slices.Contains(f.env, "CLOUDSDK_ACTIVE_CONFIG_NAME=prod-ro") {
		t.Errorf("env %v", f.env)
	}
	n := f.calls
	for _, bad := range []InstancesInput{{Env: "prod", Prefix: "web OR name~.*"}, {Env: "prod", Status: "gone"}, {Env: "dev"}} {
		if _, err := tools.Instances(ctx, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if f.calls != n {
		t.Error("invalid input ran gcloud")
	}
}

func TestLogs(t *testing.T) {
	f := &fakeGcloud{stdout: `[{"timestamp":"2026-12-22T11:59:00Z","severity":"ERROR","textPayload":"db timeout",
		"resource":{"type":"k8s_container","labels":{"namespace_name":"shop","pod_name":"checkout-1"}}},
		{"timestamp":"2026-12-22T11:58:00Z","severity":"ERROR","jsonPayload":{"message":"panic: nil map","level":"error"}}]`}
	tools := newTools(t, f)
	out, err := tools.Logs(ctx, LogsInput{Env: "prod", Filter: `resource.type="k8s_container" AND severity>=ERROR`, Since: "2h", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if out.Count != 2 || out.Entries[0].Resource != "k8s_container namespace_name=shop pod_name=checkout-1" || out.Entries[1].Message != "panic: nil map" || out.Warning == "" {
		t.Errorf("out %+v", out)
	}
	argv := strings.Join(f.argv, " ")
	if !strings.Contains(argv, "--freshness=2h --limit=40") || !strings.HasSuffix(argv, `--quiet -- resource.type="k8s_container" AND severity>=ERROR`) {
		t.Errorf("argv %s (the filter follows --; the limit is capped)", argv)
	}
	for _, bad := range []LogsInput{{Env: "prod"}, {Env: "prod", Filter: "--project=other"}, {Env: "prod", Filter: "a\nb"}, {Env: "prod", Filter: "x", Since: "1y"}} {
		if _, err := tools.Logs(ctx, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
