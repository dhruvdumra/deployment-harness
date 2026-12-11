//go:build kind

// Integration test against the local kind lab. Run `make lab-up`, then
// `make test-kind` (go test -tags kind ./internal/tools/k8s/).
package k8s

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"os/exec"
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

const (
	labEnv     = "dev"
	labNS      = "demo"
	dbSecret   = "s3cr3t-do-not-leak"        // tests/fixtures/crashloop.yaml
	awsKeyID   = "AKIA" + "IOSFODNN7EXAMPLE" // tests/fixtures/crashloop.yaml (assembled so scanners don't flag it)
	labTimeout = 5 * time.Minute
)

func labTools(t *testing.T) *Tools {
	t.Helper()
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl not installed")
	}
	cfg, err := config.Load(filepath.Join("..", "..", "..", "config", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	env, err := cfg.Env(labEnv)
	if err != nil {
		t.Fatal(err)
	}
	contexts, err := exec.Command("kubectl", "config", "get-contexts", "--output=name").Output()
	if err != nil || !slices.Contains(strings.Fields(string(contexts)), env.K8sContext) {
		t.Skipf("context %s not found; run `make lab-up` first", env.K8sContext)
	}
	al, err := audit.New(filepath.Join(t.TempDir(), "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return New(&toolkit.Toolkit{
		Server: mcp.NewServer(&mcp.Implementation{Name: "kind-test", Version: "v0"}, nil),
		Config: cfg,
		Runner: &executor.Executor{Timeout: cfg.Limits.CommandTimeout(), MaxOutputChars: cfg.Limits.MaxOutputChars},
		Audit:  al,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func assertNoSecrets(t *testing.T, what string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	for _, s := range []string{dbSecret, awsKeyID} {
		if strings.Contains(string(b), s) {
			t.Errorf("%s leaked %q", what, s)
		}
	}
}

func TestKindLab(t *testing.T) {
	tools := labTools(t)
	ctx := context.Background()

	scenarios := map[string]func(PodSummary) bool{
		"checkout-api-": func(p PodSummary) bool { // crashloop: restarted after exit 1
			lt := p.Containers[0].LastTermination
			return p.Restarts >= 1 && lt != nil && lt.ExitCode != nil && *lt.ExitCode == 1
		},
		"report-worker-": func(p PodSummary) bool { // OOM
			c := p.Containers[0]
			return p.Status == "OOMKilled" || (c.LastTermination != nil && c.LastTermination.Reason == "OOMKilled")
		},
		"notification-svc-": func(p PodSummary) bool { // bad image
			return p.Status == "ImagePullBackOff" || p.Status == "ErrImagePull"
		},
		"frontend-": func(p PodSummary) bool { return p.Status == "Running" && p.Ready == "1/1" },
	}

	found := map[string]PodSummary{}
	deadline := time.Now().Add(labTimeout)
	for len(found) < len(scenarios) {
		out, err := tools.GetPods(ctx, GetPodsInput{Env: labEnv, Namespace: labNS})
		if err != nil {
			t.Fatal(err)
		}
		for prefix, ok := range scenarios {
			for _, p := range out.Pods {
				if strings.HasPrefix(p.Name, prefix) && len(p.Containers) > 0 && ok(p) {
					found[prefix] = p
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for scenarios; reached: %v; pods: %+v", keys(found), out.Pods)
		}
		if len(found) < len(scenarios) {
			time.Sleep(5 * time.Second)
		}
	}

	// While a crash loop restarts, the previous instance can already be gone
	// (k8s_logs then returns an error); it reappears after the next restart.
	crash := found["checkout-api-"].Name
	var logs LogsOutput
	logsDeadline := time.Now().Add(3 * time.Minute)
	for {
		var err error
		logs, err = tools.Logs(ctx, LogsInput{Env: labEnv, Namespace: labNS, Pod: crash, Previous: true})
		if err == nil && strings.Contains(logs.Logs, "DATABASE_URL is not set") {
			break
		}
		if time.Now().After(logsDeadline) {
			t.Fatalf("previous logs never became available: err=%v logs=%q", err, logs.Logs)
		}
		time.Sleep(5 * time.Second)
	}
	if !strings.Contains(logs.Logs, "[REDACTED]") {
		t.Errorf("crashloop logs should contain redactions: %q", logs.Logs)
	}
	assertNoSecrets(t, "k8s_logs", logs)

	secret, err := tools.Describe(ctx, DescribeInput{Env: labEnv, Namespace: labNS, Kind: "secret", Name: "checkout-db-credentials"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(secret.SecretKeys, ",") != "password,username" {
		t.Errorf("secret keys = %v", secret.SecretKeys)
	}
	assertNoSecrets(t, "k8s_describe secret", secret)

	pod, err := tools.Describe(ctx, DescribeInput{Env: labEnv, Namespace: labNS, Kind: "pod", Name: crash})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pod.Describe, "checkout-api") {
		t.Errorf("describe = %q", pod.Describe)
	}
	assertNoSecrets(t, "k8s_describe pod", pod)

	events, err := tools.Events(ctx, EventsInput{Env: labEnv, Namespace: labNS, FieldSelector: "type=Warning"})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]bool{}
	for _, e := range events.Events {
		reasons[e.Reason] = true
	}
	if !reasons["BackOff"] && !reasons["Failed"] {
		t.Errorf("expected BackOff/Failed warnings, got %v", reasons)
	}

	// Readiness settles on its own schedule (frontend's second replica can
	// still be starting), so poll for the expected state instead of asserting
	// one snapshot.
	want := map[string]string{"checkout-api": "0/1", "frontend": "2/2"}
	var got map[string]string
	depsDeadline := time.Now().Add(2 * time.Minute)
	for {
		deps, err := tools.GetDeployments(ctx, GetDeploymentsInput{Env: labEnv, Namespace: labNS})
		if err != nil {
			t.Fatal(err)
		}
		got = map[string]string{}
		for _, d := range deps.Deployments {
			if _, ok := want[d.Name]; ok {
				got[d.Name] = d.Ready
			}
		}
		if maps.Equal(got, want) {
			break
		}
		if time.Now().After(depsDeadline) {
			t.Fatalf("deployments ready = %v, want %v", got, want)
		}
		time.Sleep(5 * time.Second)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
