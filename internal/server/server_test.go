package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

// Assembled from pieces so secret scanners don't flag the source; this is
// AWS's documentation example key ID, not a real key.
const fakeAWSKeyID = "AKIA" + "IOSFODNN7EXAMPLE"

type fakeRunner struct {
	respond func(argv []string) (*executor.Result, error)
}

func (f *fakeRunner) Run(_ context.Context, argv []string, _ executor.Options) (*executor.Result, error) {
	return f.respond(argv)
}

// connect starts the server and an MCP client over in-memory transports.
func connect(t *testing.T, runner executor.Runner, maxChars int) (*mcp.ClientSession, string) {
	t.Helper()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
environments:
  dev:     {k8s_context: kind-dev}
  staging: {k8s_context: kind-staging}
  prod:    {k8s_context: kind-prod}
limits: {max_output_chars: %d}
`, maxChars)))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Audit.Path = filepath.Join(t.TempDir(), "audit.jsonl")
	cfg.Changes.Dir = filepath.Join(t.TempDir(), "changes")
	srv, err := server.New(cfg, server.Options{Runner: runner, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.MCP.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cs.Close()
		_ = ss.Wait()
	})
	return cs, srv.AuditPath
}

func readAudit(t *testing.T, path string) []audit.Entry {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var entries []audit.Entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e audit.Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("audit line is not JSON: %q", sc.Text())
		}
		entries = append(entries, e)
	}
	return entries
}

func text(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

type toolSchema struct {
	Properties map[string]struct {
		Enum []string `json:"enum"`
	} `json:"properties"`
	Required []string `json:"required"`
}

func schemaOf(t *testing.T, tool *mcp.Tool) toolSchema {
	t.Helper()
	raw, _ := json.Marshal(tool.InputSchema)
	var s toolSchema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestToolCatalog(t *testing.T) {
	cs, _ := connect(t, &fakeRunner{}, 20000)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	read := []string{"k8s_describe", "k8s_events", "k8s_get_deployments", "k8s_get_pods", "k8s_logs", "k8s_rollout_history"}
	propose := []string{"propose_k8s_rollback", "propose_k8s_rollout_restart", "propose_k8s_scale"}
	meta := []string{"apply_change", "cancel_change", "get_audit_log", "get_change", "list_pending_changes"}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		s := schemaOf(t, tool)
		a := tool.Annotations
		if a == nil {
			t.Errorf("%s has no annotations", tool.Name)
			continue
		}
		switch {
		case slices.Contains(read, tool.Name):
			if !a.ReadOnlyHint {
				t.Errorf("%s must be annotated read-only", tool.Name)
			}
		case slices.Contains(propose, tool.Name):
			// Proposals record a change but touch no infrastructure.
			if a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
				t.Errorf("%s: annotations %+v", tool.Name, a)
			}
			if !slices.Contains(s.Required, "reason") || !slices.Contains(s.Required, "deployment") {
				t.Errorf("%s: reason and deployment must be required, got %v", tool.Name, s.Required)
			}
		case tool.Name == "apply_change":
			if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
				t.Errorf("apply_change must be annotated destructive: %+v", a)
			}
		}
		if slices.Contains(meta, tool.Name) {
			if slices.Contains(s.Required, "env") {
				t.Errorf("%s must not require an env", tool.Name)
			}
			continue
		}
		if got := strings.Join(s.Properties["env"].Enum, ","); got != "dev,prod,staging" {
			t.Errorf("%s: env enum = %q", tool.Name, got)
		}
		if !slices.Contains(s.Required, "env") || !slices.Contains(s.Required, "namespace") {
			t.Errorf("%s: env and namespace must be required, got %v", tool.Name, s.Required)
		}
	}
	slices.Sort(names)
	want := slices.Concat(meta, read, propose)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}
}

func TestCallRedactsAndAudits(t *testing.T) {
	runner := &fakeRunner{respond: func(argv []string) (*executor.Result, error) {
		// The fake skips the executor's own redaction: the toolkit must still catch it.
		return &executor.Result{Stdout: "connecting with password=hunter2 key=" + fakeAWSKeyID + "\nFATAL: DATABASE_URL not set\n"}, nil
	}}
	cs, auditPath := connect(t, runner, 20000)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "k8s_logs",
		Arguments: map[string]any{"env": "dev", "namespace": "demo", "pod": "checkout-api-x", "previous": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", text(t, res))
	}
	body := text(t, res)
	structured, _ := json.Marshal(res.StructuredContent)
	for _, out := range []string{body, string(structured)} {
		if strings.Contains(out, "hunter2") || strings.Contains(out, fakeAWSKeyID) {
			t.Errorf("secret leaked: %s", out)
		}
		if !strings.Contains(out, "DATABASE_URL not set") || !strings.Contains(out, "[REDACTED]") {
			t.Errorf("expected redacted logs, got %s", out)
		}
	}

	entries := readAudit(t, auditPath)
	if len(entries) != 1 {
		t.Fatalf("want 1 audit entry, got %d", len(entries))
	}
	e := entries[0]
	if e.Tool != "k8s_logs" || e.Env != "dev" || e.Status != "ok" || !strings.HasPrefix(e.ResultHash, "sha256:") || e.Approver != nil {
		t.Errorf("audit entry = %+v", e)
	}
	if args, _ := e.Args.(map[string]any); args["pod"] != "checkout-api-x" {
		t.Errorf("audit args = %v", e.Args)
	}
}

func TestErrorsAreRedactedAndAudited(t *testing.T) {
	runner := &fakeRunner{respond: func([]string) (*executor.Result, error) {
		return &executor.Result{ExitCode: 1, Stderr: "error: You must be logged in (token=sup3rs3cretvalue)"}, nil
	}}
	cs, auditPath := connect(t, runner, 20000)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "k8s_get_pods",
		Arguments: map[string]any{"env": "prod", "namespace": "demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := text(t, res)
	if !res.IsError || strings.Contains(body, "sup3rs3cretvalue") || !strings.Contains(body, "You must be logged in") {
		t.Errorf("IsError=%v body=%s", res.IsError, body)
	}
	entries := readAudit(t, auditPath)
	if len(entries) != 1 || entries[0].Status != "error" || strings.Contains(entries[0].Error, "sup3rs3cretvalue") {
		t.Errorf("audit = %+v", entries)
	}
}

func TestSchemaRejectsUnknownEnvBeforeRunning(t *testing.T) {
	ran := false
	cs, _ := connect(t, &fakeRunner{respond: func([]string) (*executor.Result, error) {
		ran = true
		return &executor.Result{}, nil
	}}, 20000)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "k8s_get_pods",
		Arguments: map[string]any{"env": "qa", "namespace": "demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || ran {
		t.Errorf("IsError=%v ran=%v body=%s", res.IsError, ran, text(t, res))
	}
}

func TestLargeResultsAreCapped(t *testing.T) {
	var items []string
	for i := range 400 {
		items = append(items, fmt.Sprintf(`{"metadata":{"name":"pod-%03d"},"spec":{"containers":[{"name":"app"}]},"status":{"phase":"Running"}}`, i))
	}
	runner := &fakeRunner{respond: func([]string) (*executor.Result, error) {
		return &executor.Result{Stdout: `{"items":[` + strings.Join(items, ",") + `]}`}, nil
	}}
	cs, _ := connect(t, runner, 3000)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "k8s_get_pods",
		Arguments: map[string]any{"env": "dev", "namespace": "demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", text(t, res))
	}
	var out struct {
		Count     int               `json:"count"`
		Pods      []json.RawMessage `json:"pods"`
		Truncated bool              `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(text(t, res)), &out); err != nil {
		t.Fatal(err)
	}
	if out.Count != 400 || !out.Truncated || len(out.Pods) == 0 || len(out.Pods) >= 400 {
		t.Errorf("count=%d truncated=%v pods=%d", out.Count, out.Truncated, len(out.Pods))
	}
	if n := len(text(t, res)); n > 3000 {
		t.Errorf("result is %d chars, limit 3000", n)
	}
}
