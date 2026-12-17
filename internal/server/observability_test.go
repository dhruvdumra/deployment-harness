package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

// connectObs starts a server whose environments have a Prometheus and a Loki
// (both served by api), runbooks, and a policy that keeps prod's logs out.
func connectObs(t *testing.T, api http.Handler) (*mcp.ClientSession, string, string) {
	t.Helper()
	fake := httptest.NewServer(api)
	t.Cleanup(fake.Close)
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("config/config.yaml", fmt.Sprintf(`
environments:
  dev:  {k8s_context: kind-dev, autonomy: high}
  prod: {k8s_context: kind-prod}
modules:
  prometheus: {enabled: true, url: %q}
  loki: {enabled: true, url: %q, tenant: team-a}
runbooks: {dirs: [runbooks]}
`, fake.URL, fake.URL))
	write("config/policy.yaml", `
deny_always:
  - {env: prod, tool: "loki_*", risks: [read], reason: "prod logs hold customer data"}
`)
	write("runbooks/crash.md", "---\nalerts: [KubePodCrashLooping]\n---\n# Crash loops\n\nRead the previous logs.\n")
	cfg, err := config.Load(filepath.Join(dir, "config/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, server.Options{Runner: &fakeRunner{}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.MCP.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs, srv.AuditPath, cs.InitializeResult().Instructions
}

func TestObservabilityToolsEndToEnd(t *testing.T) {
	var tenant string
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loki/api/v1/query_range":
			tenant = r.Header.Get("X-Scope-OrgID")
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"app":"web"},"values":[
				["1797504000000000000","connecting with password=hunter2 key=%s"],
				["1797503990000000000","FATAL: DATABASE_URL not set"]]}]}}`, fakeAWSKeyID)
		case "/api/v1/alerts":
			_, _ = w.Write([]byte(`{"status":"success","data":{"alerts":[{"labels":{"alertname":"KubePodCrashLooping","severity":"critical"},"state":"firing"}]}}`))
		default:
			http.NotFound(w, r)
		}
	})
	cs, auditPath, instructions := connectObs(t, api)
	ctx := context.Background()

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if strings.HasPrefix(tool.Name, "prom_") || strings.HasPrefix(tool.Name, "loki_") || strings.HasPrefix(tool.Name, "runbook_") {
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Errorf("%s must be annotated read-only", tool.Name)
			}
		}
	}
	for _, want := range []string{"prom_query", "prom_query_range", "prom_alerts", "prom_label_values", "loki_query", "loki_labels", "runbook_search", "runbook_get"} {
		if !slices.Contains(names, want) {
			t.Errorf("tool %s missing from %v", want, names)
		}
	}
	for _, want := range []string{"prom_alerts", "loki_query", "runbook_search", "dev: Prometheus and Loki"} {
		if !strings.Contains(instructions, want) {
			t.Errorf("instructions don't mention %q:\n%s", want, instructions)
		}
	}

	call := func(name string, args map[string]any) (*mcp.CallToolResult, string) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		structured, _ := json.Marshal(res.StructuredContent)
		return res, text(t, res) + string(structured)
	}

	// Log lines are redacted, and the tenant is sent.
	res, out := call("loki_query", map[string]any{"env": "dev", "query": `{app="web"}`})
	if res.IsError {
		t.Fatalf("loki_query: %s", out)
	}
	if strings.Contains(out, "hunter2") || strings.Contains(out, fakeAWSKeyID) || !strings.Contains(out, "[REDACTED]") ||
		!strings.Contains(out, "DATABASE_URL not set") || !strings.Contains(out, "untrusted") {
		t.Errorf("loki_query output: %s", out)
	}
	if tenant != "team-a" {
		t.Errorf("tenant header %q", tenant)
	}

	// The policy keeps prod's logs out, before any request is made.
	tenant = ""
	res, out = call("loki_query", map[string]any{"env": "prod", "query": `{app="web"}`})
	if !res.IsError || !strings.Contains(out, "prod logs hold customer data") || tenant != "" {
		t.Errorf("prod logs should be denied without a request: %s", out)
	}

	if res, out = call("prom_alerts", map[string]any{"env": "prod"}); res.IsError || !strings.Contains(out, "KubePodCrashLooping") {
		t.Errorf("prom_alerts: %s", out)
	}
	if res, out = call("runbook_search", map[string]any{"query": "KubePodCrashLooping"}); res.IsError || !strings.Contains(out, "crash.md") {
		t.Errorf("runbook_search: %s", out)
	}

	var statuses []string
	for _, e := range readAudit(t, auditPath) {
		statuses = append(statuses, e.Tool+":"+e.Env+":"+e.Status)
	}
	want := []string{"loki_query:dev:ok", "loki_query:prod:denied", "prom_alerts:prod:ok", "runbook_search::ok"}
	if !slices.Equal(statuses, want) {
		t.Errorf("audit = %v, want %v", statuses, want)
	}
}
