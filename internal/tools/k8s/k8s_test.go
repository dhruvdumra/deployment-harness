package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

const testConfig = `
environments:
  dev:  {k8s_context: kind-dev, autonomy: high}
  prod: {k8s_context: kind-prod, autonomy: low}
  nok8s: {aws_profile: x}
limits: {max_log_lines: 500, max_events: 3}
`

var testNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

type call struct {
	argv []string
	opts executor.Options
}

type fakeRunner struct {
	calls   []call
	respond func(argv []string) (*executor.Result, error)
}

func (f *fakeRunner) Run(_ context.Context, argv []string, opts executor.Options) (*executor.Result, error) {
	f.calls = append(f.calls, call{argv, opts})
	if f.respond == nil {
		return &executor.Result{}, nil
	}
	return f.respond(argv)
}

func (f *fakeRunner) last(t *testing.T) call {
	t.Helper()
	if len(f.calls) == 0 {
		t.Fatal("runner was not called")
	}
	return f.calls[len(f.calls)-1]
}

func ok(stdout string) func([]string) (*executor.Result, error) {
	return func([]string) (*executor.Result, error) { return &executor.Result{Stdout: stdout}, nil }
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newTools(t *testing.T, r *fakeRunner) *Tools {
	t.Helper()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	al, err := audit.New(filepath.Join(t.TempDir(), "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	tk := &toolkit.Toolkit{
		Server: mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil),
		Config: cfg, Runner: r, Audit: al,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	tools := New(tk)
	tools.now = func() time.Time { return testNow }
	return tools
}

func hasArg(argv []string, want string) bool { return slices.Contains(argv, want) }

func TestGetPodsSummarizesFailureModes(t *testing.T) {
	r := &fakeRunner{respond: ok(fixture(t, "pods.json"))}
	out, err := newTools(t, r).GetPods(context.Background(), GetPodsInput{Env: "dev", Namespace: "demo", LabelSelector: "tier in (web,api)"})
	if err != nil {
		t.Fatal(err)
	}

	c := r.last(t)
	for _, want := range []string{"kubectl", "--context=kind-dev", "get", "pods", "--namespace=demo", "--selector=tier in (web,api)", "--output=json"} {
		if !hasArg(c.argv, want) {
			t.Errorf("argv %q missing %q", c.argv, want)
		}
	}
	if !c.opts.Raw {
		t.Error("JSON output should be fetched raw and redacted after summarizing")
	}

	want := map[string]struct {
		status, ready string
		restarts      int
	}{
		"checkout-api-6d8f7b9c4-x2k9p":     {"CrashLoopBackOff", "0/1", 6},
		"report-worker-5c9d8f7b6-q7w2e":    {"OOMKilled", "0/1", 3},
		"notification-svc-7f6c5d4b3-m3n4b": {"ImagePullBackOff", "0/1", 0},
		"frontend-5b7c8d9e6-abcde":         {"Running", "2/2", 1},
		"migrate-job-abc12":                {"Init:CrashLoopBackOff", "0/1", 0},
		"old-pod-zzz":                      {"Terminating", "1/1", 0},
		"unschedulable-pod":                {"Pending", "0/1", 0},
	}
	if out.Count != len(want) || len(out.Pods) != len(want) {
		t.Fatalf("got %d pods, want %d", len(out.Pods), len(want))
	}
	for _, p := range out.Pods {
		w, found := want[p.Name]
		if !found {
			t.Errorf("unexpected pod %s", p.Name)
			continue
		}
		if p.Status != w.status || p.Ready != w.ready || p.Restarts != w.restarts {
			t.Errorf("%s: got status=%s ready=%s restarts=%d, want %s %s %d", p.Name, p.Status, p.Ready, p.Restarts, w.status, w.ready, w.restarts)
		}
	}

	crash := out.Pods[0]
	if crash.Age != "10m" {
		t.Errorf("age = %q, want 10m", crash.Age)
	}
	lt := crash.Containers[0].LastTermination
	if lt == nil || lt.Reason != "Error" || lt.ExitCode == nil || *lt.ExitCode != 1 {
		t.Errorf("last termination = %+v, want Error exit 1", lt)
	}
	if out.Pods[3].Age != "2d" {
		t.Errorf("frontend age = %q, want 2d", out.Pods[3].Age)
	}
}

func TestGetDeployments(t *testing.T) {
	r := &fakeRunner{respond: ok(fixture(t, "deployments.json"))}
	out, err := newTools(t, r).GetDeployments(context.Background(), GetDeploymentsInput{Env: "prod", Namespace: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasArg(r.last(t).argv, "--context=kind-prod") {
		t.Error("prod env must use the prod context")
	}
	d := out.Deployments[0]
	if d.Ready != "0/2" || d.Revision != "3" || len(d.UnhealthyConditions) != 1 || d.UnhealthyConditions[0].Reason != "MinimumReplicasUnavailable" {
		t.Errorf("checkout-api summary = %+v", d)
	}
	if d.Images[0] != "api=busybox:1.36" {
		t.Errorf("images = %v", d.Images)
	}
	f := out.Deployments[1]
	if f.Ready != "1/1" || f.Desired != 1 || len(f.UnhealthyConditions) != 0 {
		t.Errorf("frontend summary = %+v (replicas defaults to 1)", f)
	}
}

func TestEventsNewestFirstAndLimited(t *testing.T) {
	r := &fakeRunner{respond: ok(fixture(t, "events.json"))}
	out, err := newTools(t, r).Events(context.Background(), EventsInput{Env: "dev", Namespace: "demo", FieldSelector: "type=Warning"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasArg(r.last(t).argv, "--field-selector=type=Warning") {
		t.Errorf("argv = %q", r.last(t).argv)
	}
	if out.Total != 4 || out.Returned != 3 {
		t.Fatalf("total=%d returned=%d, want 4 and 3 (max_events=3)", out.Total, out.Returned)
	}
	var reasons []string
	for _, e := range out.Events {
		reasons = append(reasons, e.Reason)
	}
	if got := strings.Join(reasons, ","); got != "Failed,BackOff,FailedScheduling" {
		t.Errorf("order = %s, want newest first", got)
	}
	if out.Events[0].Count != 4 || out.Events[0].Object != "Pod/notification-svc-7f6c5d4b3-m3n4b" {
		t.Errorf("series event = %+v", out.Events[0])
	}
	if out.Events[1].Count != 25 || out.Events[1].LastSeen != "1m" {
		t.Errorf("backoff event = %+v", out.Events[1])
	}
}

func TestDescribe(t *testing.T) {
	r := &fakeRunner{respond: ok("Name: checkout-api\nNamespace: demo\n")}
	out, err := newTools(t, r).Describe(context.Background(), DescribeInput{Env: "dev", Kind: "deployment", Name: "checkout-api", Namespace: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	c := r.last(t)
	if !hasArg(c.argv, "describe") || !hasArg(c.argv, "deployment") || !hasArg(c.argv, "checkout-api") || c.opts.Raw {
		t.Errorf("call = %+v", c)
	}
	if !strings.Contains(out.Describe, "Name: checkout-api") {
		t.Errorf("describe = %q", out.Describe)
	}
}

func TestDescribeSecretReturnsKeyNamesOnly(t *testing.T) {
	for _, kind := range []string{"secret", "Secret", "secrets", "secrets.v1", "Secret.v1."} {
		t.Run(kind, func(t *testing.T) {
			r := &fakeRunner{respond: func(argv []string) (*executor.Result, error) {
				if hasArg(argv, "describe") || hasArg(argv, "--output=json") || hasArg(argv, "--output=yaml") {
					t.Fatalf("secret values could be read: %q", argv)
				}
				if !hasArg(argv, secretKeysTemplate) {
					t.Fatalf("expected key-names-only template, got %q", argv)
				}
				return &executor.Result{Stdout: "Opaque\npassword\nusername\n"}, nil
			}}
			out, err := newTools(t, r).Describe(context.Background(), DescribeInput{Env: "dev", Kind: kind, Name: "db-creds", Namespace: "demo"})
			if err != nil {
				t.Fatal(err)
			}
			if out.Kind != "Secret" || out.SecretType != "Opaque" || strings.Join(out.SecretKeys, ",") != "password,username" || out.Describe != "" {
				t.Errorf("out = %+v", out)
			}
		})
	}
}

func TestLogsArguments(t *testing.T) {
	cases := []struct {
		name    string
		in      LogsInput
		want    []string
		notWant []string
	}{
		{"defaults", LogsInput{Env: "dev", Pod: "p", Namespace: "demo"},
			[]string{"logs", "p", "--tail=200", "--since=15m"}, []string{"--previous=true", "--timestamps=true"}},
		{"tail capped", LogsInput{Env: "dev", Pod: "p", Namespace: "demo", Tail: 100000},
			[]string{"--tail=500"}, nil},
		{"previous ignores since", LogsInput{Env: "dev", Pod: "p", Namespace: "demo", Since: "2h", Previous: true},
			[]string{"--previous=true"}, []string{"--since=2h"}},
		{"container and timestamps", LogsInput{Env: "dev", Pod: "p", Namespace: "demo", Container: "api", Since: "30s", Timestamps: true},
			[]string{"--container=api", "--since=30s", "--timestamps=true"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRunner{respond: ok("line one\nline two\n")}
			out, err := newTools(t, r).Logs(context.Background(), tc.in)
			if err != nil {
				t.Fatal(err)
			}
			argv := r.last(t).argv
			for _, w := range tc.want {
				if !hasArg(argv, w) {
					t.Errorf("argv %q missing %q", argv, w)
				}
			}
			for _, nw := range tc.notWant {
				if hasArg(argv, nw) {
					t.Errorf("argv %q should not contain %q", argv, nw)
				}
			}
			if out.LineCount != 2 || out.Warning == "" {
				t.Errorf("out = %+v", out)
			}
		})
	}
}

func TestLogsUnavailableIsAnError(t *testing.T) {
	r := &fakeRunner{respond: ok("unable to retrieve container logs for containerd://03f8f264effa\n")}
	_, err := newTools(t, r).Logs(context.Background(), LogsInput{Env: "dev", Namespace: "demo", Pod: "p", Previous: true})
	if err == nil || !strings.Contains(err.Error(), "previous container instance's logs") || !strings.Contains(err.Error(), "retry") {
		t.Errorf("err = %v", err)
	}

	// The same words inside real multi-line logs are just logs.
	r = &fakeRunner{respond: ok("unable to retrieve container logs for x\nsecond line\n")}
	if _, err := newTools(t, r).Logs(context.Background(), LogsInput{Env: "dev", Namespace: "demo", Pod: "p"}); err != nil {
		t.Errorf("multi-line logs must not be treated as unavailable: %v", err)
	}
}

func TestInputValidationBlocksInjection(t *testing.T) {
	ctx := context.Background()
	r := &fakeRunner{}
	tools := newTools(t, r)
	bad := map[string]func() error{
		"namespace flag": func() error {
			_, err := tools.GetPods(ctx, GetPodsInput{Env: "dev", Namespace: "--all-namespaces"})
			return err
		},
		"namespace -A": func() error { _, err := tools.GetPods(ctx, GetPodsInput{Env: "dev", Namespace: "-A"}); return err },
		"namespace shell": func() error {
			_, err := tools.GetPods(ctx, GetPodsInput{Env: "dev", Namespace: "demo;rm -rf /"})
			return err
		},
		"empty namespace": func() error { _, err := tools.GetPods(ctx, GetPodsInput{Env: "dev"}); return err },
		"selector flag": func() error {
			_, err := tools.GetPods(ctx, GetPodsInput{Env: "dev", Namespace: "demo", LabelSelector: "-o=yaml"})
			return err
		},
		"selector quote": func() error {
			_, err := tools.GetPods(ctx, GetPodsInput{Env: "dev", Namespace: "demo", LabelSelector: "a='b'"})
			return err
		},
		"pod kubeconfig": func() error {
			_, err := tools.Logs(ctx, LogsInput{Env: "dev", Namespace: "demo", Pod: "--kubeconfig=/tmp/evil"})
			return err
		},
		"container flag": func() error {
			_, err := tools.Logs(ctx, LogsInput{Env: "dev", Namespace: "demo", Pod: "p", Container: "-f"})
			return err
		},
		"since words": func() error {
			_, err := tools.Logs(ctx, LogsInput{Env: "dev", Namespace: "demo", Pod: "p", Since: "15 minutes"})
			return err
		},
		"negative tail": func() error {
			_, err := tools.Logs(ctx, LogsInput{Env: "dev", Namespace: "demo", Pod: "p", Tail: -5})
			return err
		},
		"kind with space": func() error {
			_, err := tools.Describe(ctx, DescribeInput{Env: "dev", Namespace: "demo", Kind: "pod --raw", Name: "x"})
			return err
		},
		"kind with slash": func() error {
			_, err := tools.Describe(ctx, DescribeInput{Env: "dev", Namespace: "demo", Kind: "pods/exec", Name: "x"})
			return err
		},
		"name uppercase": func() error {
			_, err := tools.Describe(ctx, DescribeInput{Env: "dev", Namespace: "demo", Kind: "pod", Name: "X"})
			return err
		},
		"field sel flag": func() error {
			_, err := tools.Events(ctx, EventsInput{Env: "dev", Namespace: "demo", FieldSelector: "--watch"})
			return err
		},
		"unknown env":     func() error { _, err := tools.GetPods(ctx, GetPodsInput{Env: "qa", Namespace: "demo"}); return err },
		"env without k8s": func() error { _, err := tools.GetPods(ctx, GetPodsInput{Env: "nok8s", Namespace: "demo"}); return err },
		"missing env":     func() error { _, err := tools.GetPods(ctx, GetPodsInput{Namespace: "demo"}); return err },
	}
	for name, fn := range bad {
		t.Run(name, func(t *testing.T) {
			err := fn()
			var ie *toolkit.InputError
			if !errors.As(err, &ie) {
				t.Fatalf("want InputError, got %v", err)
			}
		})
	}
	if len(r.calls) != 0 {
		t.Errorf("kubectl must not run for invalid input; ran %d times: %q", len(r.calls), r.calls[0].argv)
	}
}

func TestUnknownEnvListsValidEnvs(t *testing.T) {
	_, err := newTools(t, &fakeRunner{}).GetPods(context.Background(), GetPodsInput{Env: "qa", Namespace: "demo"})
	if err == nil || !strings.Contains(err.Error(), "dev, nok8s, prod") {
		t.Errorf("err = %v", err)
	}
}

func TestKubectlFailuresAreReported(t *testing.T) {
	ctx := context.Background()
	t.Run("server error", func(t *testing.T) {
		r := &fakeRunner{respond: func([]string) (*executor.Result, error) {
			return &executor.Result{ExitCode: 1, Stderr: "Error from server (NotFound): pods \"nope\" not found\n"}, nil
		}}
		_, err := newTools(t, r).Logs(ctx, LogsInput{Env: "dev", Namespace: "demo", Pod: "nope"})
		if err == nil || !strings.Contains(err.Error(), `pods "nope" not found`) || !strings.Contains(err.Error(), "kind-dev") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("kubectl missing", func(t *testing.T) {
		r := &fakeRunner{respond: func([]string) (*executor.Result, error) {
			return nil, fmt.Errorf("%w: kubectl", executor.ErrNotFound)
		}}
		_, err := newTools(t, r).GetPods(ctx, GetPodsInput{Env: "dev", Namespace: "demo"})
		if err == nil || !strings.Contains(err.Error(), "kubectl is not installed") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("output overflow", func(t *testing.T) {
		r := &fakeRunner{respond: func([]string) (*executor.Result, error) {
			return &executor.Result{Stdout: `{"items":[`, Overflow: true}, nil
		}}
		_, err := newTools(t, r).GetPods(ctx, GetPodsInput{Env: "dev", Namespace: "demo"})
		if err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("bad json", func(t *testing.T) {
		r := &fakeRunner{respond: ok("not json")}
		_, err := newTools(t, r).GetPods(ctx, GetPodsInput{Env: "dev", Namespace: "demo"})
		if err == nil || !strings.Contains(err.Error(), "parsing kubectl output") {
			t.Errorf("err = %v", err)
		}
	})
}

func TestKubeconfigOverride(t *testing.T) {
	kc := filepath.Join(t.TempDir(), "dev.yaml") // absolute on every OS
	cfg, err := config.Parse([]byte("environments:\n  dev: {k8s_context: c, kubeconfig: '" + kc + "'}\n"))
	if err != nil {
		t.Fatal(err)
	}
	r := &fakeRunner{respond: ok(`{"items":[]}`)}
	al, _ := audit.New(filepath.Join(t.TempDir(), "a.jsonl"))
	tk := &toolkit.Toolkit{Server: mcp.NewServer(&mcp.Implementation{Name: "t", Version: "v"}, nil), Config: cfg, Runner: r, Audit: al}
	out, err := New(tk).GetPods(context.Background(), GetPodsInput{Env: "dev", Namespace: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasArg(r.last(t).argv, "--kubeconfig="+kc) {
		t.Errorf("argv = %q", r.last(t).argv)
	}
	if out.Pods == nil || out.Count != 0 {
		t.Errorf("empty list should give an empty, non-nil slice: %+v", out)
	}
}
