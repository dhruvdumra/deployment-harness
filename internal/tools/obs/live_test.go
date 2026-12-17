//go:build observability

// The observability integration test runs the tools against a real
// Prometheus and Loki: scripts/obs-up.sh starts them, then
//
//	PROM_URL=http://localhost:9090 LOKI_URL=http://localhost:3100 go test -tags observability ./internal/tools/obs/
package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/httpapi"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

func liveTools(t *testing.T) *Tools {
	t.Helper()
	prom, loki := os.Getenv("PROM_URL"), os.Getenv("LOKI_URL")
	if prom == "" || loki == "" {
		t.Skip("set PROM_URL and LOKI_URL (scripts/obs-up.sh starts both)")
	}
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
environments:
  lab: {k8s_context: none}
modules:
  prometheus: {enabled: true, url: %q}
  loki: {enabled: true, url: %q}
`, prom, loki)))
	if err != nil {
		t.Fatal(err)
	}
	al, err := audit.New(filepath.Join(t.TempDir(), "a.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	tk := &toolkit.Toolkit{
		Server: mcp.NewServer(&mcp.Implementation{Name: "t", Version: "v"}, nil), Config: cfg,
		HTTP: &httpapi.Client{Timeout: 20 * time.Second}, Audit: al, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return New(tk)
}

// eventually retries f until it succeeds or a minute passes: Prometheus
// needs a few scrapes and rule evaluations, Loki a moment to index.
func eventually(t *testing.T, what string, f func() error) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		err := f()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(2 * time.Second)
	}
}

func TestLivePrometheus(t *testing.T) {
	tools := liveTools(t)
	ctx := context.Background()

	eventually(t, "up{job=prometheus}", func() error {
		out, err := tools.PromQuery(ctx, PromQueryInput{Env: "lab", Query: `up{job="prometheus"}`})
		if err != nil {
			return err
		}
		if len(out.Series) != 1 || out.Series[0].Value != "1" {
			return fmt.Errorf("got %+v", out)
		}
		return nil
	})

	eventually(t, "range query", func() error {
		out, err := tools.PromQueryRange(ctx, PromQueryRangeInput{Env: "lab", Query: `up`, Since: "5m"})
		if err != nil {
			return err
		}
		if len(out.Series) == 0 || out.Series[0].Count < 2 || out.Series[0].Max != "1" {
			return fmt.Errorf("got %+v", out)
		}
		if n := len(out.Series[0].Samples); n > tools.tk.Config.Limits.MaxPoints {
			return fmt.Errorf("%d samples, more than max_points", n)
		}
		return nil
	})

	eventually(t, "the lab alert", func() error {
		out, err := tools.PromAlerts(ctx, PromAlertsInput{Env: "lab"})
		if err != nil {
			return err
		}
		if out.Total != 1 || out.Alerts[0].Name != "LabAlwaysFiring" || out.Alerts[0].Severity != "warning" ||
			out.Alerts[0].Annotations["summary"] == "" {
			return fmt.Errorf("got %+v", out)
		}
		return nil
	})

	names, err := tools.PromLabelValues(ctx, PromLabelValuesInput{Env: "lab", Label: "__name__", Contains: "prometheus_build"})
	if err != nil || !slices.Contains(names.Values, "prometheus_build_info") {
		t.Errorf("label values %+v %v", names, err)
	}

	if _, err := tools.PromQuery(ctx, PromQueryInput{Env: "lab", Query: "sum(up"}); err == nil ||
		!strings.Contains(err.Error(), "parse error") {
		t.Errorf("a PromQL error should come back with Prometheus' explanation: %v", err)
	}
}

func TestLiveLoki(t *testing.T) {
	tools := liveTools(t)
	ctx := context.Background()
	run := fmt.Sprintf("run-%d", time.Now().UnixNano())

	// Push a few lines for this run.
	now := time.Now()
	var values [][2]string
	for i, line := range []string{"GET /health 200", "GET /checkout 500 error: upstream timeout", "panic: nil map", "GET /checkout 500 error: upstream timeout"} {
		values = append(values, [2]string{fmt.Sprint(now.Add(time.Duration(i-10) * time.Second).UnixNano()), line})
	}
	body, _ := json.Marshal(map[string]any{"streams": []any{map[string]any{
		"stream": map[string]string{"app": "web", "run": run},
		"values": values,
	}}})
	resp, err := http.Post(os.Getenv("LOKI_URL")+"/loki/api/v1/push", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("push: %s", resp.Status)
	}

	eventually(t, "log query", func() error {
		out, err := tools.LokiQuery(ctx, LokiQueryInput{Env: "lab", Query: fmt.Sprintf(`{run=%q} |= "error"`, run), Since: "10m"})
		if err != nil {
			return err
		}
		if out.LineCount != 2 || out.Streams[0].Lines[0].Line != "GET /checkout 500 error: upstream timeout" || out.Warning == "" {
			return fmt.Errorf("got %+v", out)
		}
		return nil
	})

	eventually(t, "metric query", func() error {
		out, err := tools.LokiQuery(ctx, LokiQueryInput{Env: "lab", Since: "10m",
			Query: fmt.Sprintf(`sum(count_over_time({run=%q}[10m]))`, run)})
		if err != nil {
			return err
		}
		if out.ResultType != "matrix" || len(out.Series) != 1 || out.Series[0].Max != "4" {
			return fmt.Errorf("got %+v", out)
		}
		return nil
	})

	eventually(t, "labels", func() error {
		out, err := tools.LokiLabels(ctx, LokiLabelsInput{Env: "lab", Label: "run"})
		if err != nil {
			return err
		}
		if !slices.Contains(out.Values, run) {
			return fmt.Errorf("got %+v", out)
		}
		return nil
	})

	if _, err := tools.LokiQuery(ctx, LokiQueryInput{Env: "lab", Query: `{run=`}); err == nil || !strings.Contains(err.Error(), "parse error") {
		t.Errorf("a LogQL error should come back with Loki's explanation: %v", err)
	}
}
