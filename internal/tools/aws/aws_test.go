package aws

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

type fakeAWS struct {
	calls  [][]string
	stdout string
	code   int
}

func (f *fakeAWS) Run(_ context.Context, argv []string, opts executor.Options) (*executor.Result, error) {
	f.calls = append(f.calls, argv)
	if !opts.Raw || !slices.Contains(opts.Env, "AWS_PAGER=") {
		return nil, errors.New("aws must run raw (the toolkit redacts) and without a pager")
	}
	return &executor.Result{Argv: argv, ExitCode: f.code, Stdout: f.stdout, Stderr: "An error occurred (AccessDenied)"}, nil
}

func (f *fakeAWS) last() []string { return f.calls[len(f.calls)-1] }

var now = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

func newTools(t *testing.T, f *fakeAWS) *Tools {
	t.Helper()
	cfg, err := config.Parse([]byte(`
environments:
  dev:  {aws_profile: dev-ro, aws_region: eu-west-1}
  prod: {aws_profile: prod-ro}
  qa:   {}
modules: {aws: true}
limits: {max_events: 2, max_log_lines: 50}
`))
	if err != nil {
		t.Fatal(err)
	}
	al, _ := audit.New(filepath.Join(t.TempDir(), "a.jsonl"))
	tk := &toolkit.Toolkit{Server: mcp.NewServer(&mcp.Implementation{Name: "t", Version: "v"}, nil), Config: cfg,
		Runner: f, Audit: al, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	Register(tk)
	tools := New(tk)
	tools.now = func() time.Time { return now }
	return tools
}

var ctx = context.Background()

func has(argv []string, want ...string) bool {
	for _, w := range want {
		if !slices.Contains(argv, w) {
			return false
		}
	}
	return true
}

func TestIdentityUsesTheEnvsProfileAndRegion(t *testing.T) {
	f := &fakeAWS{stdout: `{"Account":"123456789012","Arn":"arn:aws:iam::123456789012:role/devops-ro"}`}
	tools := newTools(t, f)
	out, err := tools.Identity(ctx, IdentityInput{Env: "dev"})
	if err != nil || out.Account != "123456789012" || out.Region != "eu-west-1" {
		t.Fatalf("%+v %v", out, err)
	}
	if !has(f.last(), "aws", "sts", "get-caller-identity", "--profile=dev-ro", "--region=eu-west-1", "--output=json", "--no-cli-pager") {
		t.Errorf("argv %v", f.last())
	}
	if _, err := tools.Identity(ctx, IdentityInput{Env: "prod"}); err != nil || slices.ContainsFunc(f.last(), func(a string) bool { return strings.HasPrefix(a, "--region") }) {
		t.Errorf("prod without a region: %v %v", f.last(), err)
	}
	n := len(f.calls)
	if _, err := tools.Identity(ctx, IdentityInput{Env: "qa"}); err == nil || !strings.Contains(err.Error(), "no aws_profile") {
		t.Errorf("qa: %v", err)
	}
	if len(f.calls) != n {
		t.Error("an env without a profile must not fall back to default credentials")
	}
	f.code = 254
	if _, err := tools.Identity(ctx, IdentityInput{Env: "dev"}); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Errorf("CLI error: %v", err)
	}
}

func TestAlarms(t *testing.T) {
	f := &fakeAWS{stdout: `{"MetricAlarms":[
		{"AlarmName":"old","StateValue":"ALARM","StateUpdatedTimestamp":"2026-12-20T10:00:00Z"},
		{"AlarmName":"api-5xx","StateValue":"ALARM","StateReason":"Threshold Crossed","StateUpdatedTimestamp":"2026-12-22T11:00:00Z",
		 "MetricName":"HTTPCode_Target_5XX_Count","Namespace":"AWS/ApplicationELB","Dimensions":[{"Name":"LoadBalancer","Value":"app/web/1"}]}],
		"CompositeAlarms":[{"AlarmName":"checkout-down","StateValue":"ALARM","StateUpdatedTimestamp":"2026-12-22T11:30:00Z"}]}`}
	tools := newTools(t, f)
	out, err := tools.Alarms(ctx, AlarmsInput{Env: "dev", Prefix: "api"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Total != 3 || len(out.Alarms) != 2 || !out.Truncated || out.Alarms[0].Name != "checkout-down" || !out.Alarms[0].Composite ||
		out.Alarms[1].Dimensions["LoadBalancer"] != "app/web/1" {
		t.Errorf("alarms %+v", out)
	}
	if !has(f.last(), "--state-value=ALARM", "--alarm-name-prefix=api") {
		t.Errorf("argv %v", f.last())
	}
	for _, bad := range []AlarmsInput{{Env: "dev", State: "BROKEN"}, {Env: "dev", Prefix: "--profile=admin"}, {Env: "dev", Prefix: "a\nb"}} {
		if _, err := tools.Alarms(ctx, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestInstances(t *testing.T) {
	f := &fakeAWS{stdout: `{"Reservations":[{"Instances":[{"InstanceId":"i-1","InstanceType":"t3.small","State":{"Name":"stopped"},
		"StateReason":{"Message":"Client.UserInitiatedShutdown"},"Placement":{"AvailabilityZone":"eu-west-1a"},"Tags":[{"Key":"Name","Value":"web-1"}]}]}]}`}
	tools := newTools(t, f)
	out, err := tools.Instances(ctx, InstancesInput{Env: "dev", Name: "web-*", State: "stopped"})
	if err != nil || out.Count != 1 || out.Instances[0].Name != "web-1" || out.Instances[0].Reason == "" {
		t.Fatalf("%+v %v", out, err)
	}
	if !has(f.last(), "--filters", "Name=tag:Name,Values=web-*", "Name=instance-state-name,Values=stopped") {
		t.Errorf("argv %v", f.last())
	}
	for _, bad := range []InstancesInput{{Env: "dev", Name: "a,Values=b"}, {Env: "dev", Name: "-x"}, {Env: "dev", State: "gone"}} {
		if _, err := tools.Instances(ctx, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestLogs(t *testing.T) {
	f := &fakeAWS{stdout: `{"events":[{"timestamp":1797505200000,"logStreamName":"web/1","message":"ERROR db timeout\n"}],"NextToken":"x"}`}
	tools := newTools(t, f)
	out, err := tools.Logs(ctx, LogsInput{Env: "prod", LogGroup: "/ecs/web", Filter: "?ERROR ?Exception", Since: "2h", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if out.Count != 1 || out.Events[0].Message != "ERROR db timeout" || !out.Truncated || out.Warning == "" {
		t.Errorf("logs %+v", out)
	}
	if !has(f.last(), "--log-group-name=/ecs/web", "--filter-pattern=?ERROR ?Exception", "--max-items=50",
		"--start-time="+strconv.FormatInt(now.Add(-2*time.Hour).UnixMilli(), 10)) {
		t.Errorf("argv %v (limit capped at max_log_lines, start 2h ago)", f.last())
	}
	for _, bad := range []LogsInput{{Env: "prod", LogGroup: "--x"}, {Env: "prod", LogGroup: "a b"}, {Env: "prod", LogGroup: "/a", Since: "30d"},
		{Env: "prod", LogGroup: "/a", Since: "1y"}, {Env: "prod", LogGroup: "/a", Filter: "a\nb"}} {
		if _, err := tools.Logs(ctx, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
