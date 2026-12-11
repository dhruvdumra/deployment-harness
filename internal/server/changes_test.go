package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

// fakeCluster answers the kubectl calls the scale flow makes, for one
// deployment demo/web, and records every call.
type fakeCluster struct {
	mu         sync.Mutex
	replicas   int
	generation int64
	calls      []string
}

var replicasRE = regexp.MustCompile(`--replicas=(\d+)`)
var currentRE = regexp.MustCompile(`--current-replicas=(\d+)`)

func (f *fakeCluster) Run(_ context.Context, argv []string, _ executor.Options) (*executor.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// argv: kubectl --context=X --request-timeout=Ns <args...>
	cmd := strings.Join(argv[3:], " ")
	f.calls = append(f.calls, argv[1]+" "+cmd)
	ok := func(out string) (*executor.Result, error) { return &executor.Result{Stdout: out}, nil }
	switch {
	case strings.HasPrefix(cmd, "get deployment web --namespace=demo"):
		return ok(fmt.Sprintf(`{"metadata":{"name":"web","namespace":"demo","uid":"uid-1","generation":%d,
			"annotations":{"deployment.kubernetes.io/revision":"3"}},
			"spec":{"replicas":%d,"selector":{"matchLabels":{"app":"web"}},"template":{}},
			"status":{"readyReplicas":%d}}`, f.generation, f.replicas, f.replicas))
	case strings.HasPrefix(cmd, "get horizontalpodautoscalers"):
		return ok(`{"items":[]}`)
	case strings.HasPrefix(cmd, "scale deployment/web") && strings.Contains(cmd, "--dry-run=server"):
		return ok("deployment.apps/web scaled (server dry run)")
	case strings.HasPrefix(cmd, "scale deployment/web"):
		want, _ := strconv.Atoi(replicasRE.FindStringSubmatch(cmd)[1])
		if m := currentRE.FindStringSubmatch(cmd); m != nil && m[1] != strconv.Itoa(f.replicas) {
			return &executor.Result{ExitCode: 1, Stderr: "error: Expected replicas to be " + m[1] + ", was " + strconv.Itoa(f.replicas)}, nil
		}
		f.replicas, f.generation = want, f.generation+1
		return ok("deployment.apps/web scaled")
	case strings.HasPrefix(cmd, "get pods"):
		return ok(`{"items":[]}`)
	}
	return &executor.Result{ExitCode: 1, Stderr: "fake cluster: unexpected command: " + cmd}, nil
}

func (f *fakeCluster) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeCluster) state() (int, int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.replicas, f.generation
}

type harness struct {
	cs        *mcp.ClientSession
	srv       *server.Server
	cfg       *config.Config
	cluster   *fakeCluster
	auditPath string
}

// start runs a server with dev at autonomy high and prod at low, an
// optional policy.yaml, and the fake cluster.
func start(t *testing.T, policyYAML string) *harness {
	t.Helper()
	cfg, err := config.Parse([]byte(`
environments:
  dev:     {k8s_context: kind-dev, autonomy: high}
  staging: {k8s_context: kind-staging, autonomy: medium}
  prod:    {k8s_context: kind-prod, autonomy: low}
`))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg.Audit.Path = filepath.Join(dir, "audit.jsonl")
	cfg.Changes.Dir = filepath.Join(dir, "changes")
	if policyYAML != "" {
		cfg.PolicyFile = filepath.Join(dir, "policy.yaml")
		if err := os.WriteFile(cfg.PolicyFile, []byte(policyYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cluster := &fakeCluster{replicas: 2, generation: 7}
	srv, err := server.New(cfg, server.Options{Runner: cluster, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.MCP.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cs.Close()
		_ = ss.Wait()
	})
	return &harness{cs: cs, srv: srv, cfg: cfg, cluster: cluster, auditPath: srv.AuditPath}
}

// call invokes a tool and decodes its structured result into out (if not
// nil). It returns the error text when the tool reports an error.
func (h *harness) call(t *testing.T, tool string, args map[string]any, out any) string {
	t.Helper()
	res, err := h.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if res.IsError {
		return text(t, res)
	}
	if out != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s: decoding %s: %v", tool, raw, err)
		}
	}
	return ""
}

func (h *harness) mustCall(t *testing.T, tool string, args map[string]any, out any) {
	t.Helper()
	if msg := h.call(t, tool, args, out); msg != "" {
		t.Fatalf("%s failed: %s", tool, msg)
	}
}

type proposal struct {
	ChangeID string   `json:"change_id"`
	Status   string   `json:"status"`
	Risk     string   `json:"risk"`
	Summary  string   `json:"summary"`
	Diff     string   `json:"diff"`
	Warnings []string `json:"warnings"`
	Undo     string   `json:"undo"`
	Policy   string   `json:"policy"`
	NextStep string   `json:"next_step"`
}

type change struct {
	ChangeID string `json:"change_id"`
	Status   string `json:"status"`
	Result   string `json:"result"`
	Error    string `json:"error"`
	Approval *struct {
		By   string `json:"by"`
		Auto bool   `json:"auto"`
	} `json:"approval"`
	NextStep string `json:"next_step"`
}

func scaleArgs(env string, replicas int) map[string]any {
	return map[string]any{
		"env": env, "namespace": "demo", "deployment": "web", "replicas": replicas,
		"reason": "p99 latency doubled after the traffic spike; two more replicas restore headroom. Undo: scale back to 2.",
	}
}

func TestDevChangeIsAutoApprovedAndApplied(t *testing.T) {
	h := start(t, "")
	var p proposal
	h.mustCall(t, "propose_k8s_scale", scaleArgs("dev", 4), &p)
	if p.Status != "approved" || p.Risk != "write" || !strings.Contains(p.Policy, `autonomy "high"`) {
		t.Errorf("proposal = %+v", p)
	}
	if p.Summary != "Scale deployment demo/web in dev from 2 to 4 replicas" || !strings.Contains(p.Diff, "-  replicas: 2\n+  replicas: 4") {
		t.Errorf("summary %q diff %q", p.Summary, p.Diff)
	}
	if !strings.Contains(p.Undo, "replicas=2") || !strings.Contains(p.NextStep, "apply_change") {
		t.Errorf("undo %q next %q", p.Undo, p.NextStep)
	}
	if replicas, _ := h.cluster.state(); replicas != 2 {
		t.Fatalf("proposing must not change the cluster (replicas %d)", replicas)
	}
	if !slicesContains(h.cluster.commands(), "--context=kind-dev scale deployment/web --namespace=demo --replicas=4 --dry-run=server") {
		t.Errorf("no server-side dry run: %v", h.cluster.commands())
	}

	var c change
	h.mustCall(t, "apply_change", map[string]any{"change_id": p.ChangeID}, &c)
	if c.Status != "applied" || c.Result != "deployment.apps/web scaled" || c.Approval == nil || !c.Approval.Auto {
		t.Errorf("applied change = %+v", c)
	}
	if replicas, _ := h.cluster.state(); replicas != 4 {
		t.Errorf("replicas = %d, want 4", replicas)
	}
	if !slicesContains(h.cluster.commands(), "--context=kind-dev scale deployment/web --namespace=demo --replicas=4 --current-replicas=2") {
		t.Errorf("apply should use the --current-replicas precondition: %v", h.cluster.commands())
	}

	entries := readAudit(t, h.auditPath)
	byTool := map[string]int{}
	for i, e := range entries {
		byTool[e.Tool] = i
	}
	prop, apply := entries[byTool["propose_k8s_scale"]], entries[byTool["apply_change"]]
	if prop.ChangeID != p.ChangeID || prop.Decision != "allow" || prop.Risk != "write" || prop.Status != "ok" {
		t.Errorf("propose audit = %+v", prop)
	}
	if apply.ChangeID != p.ChangeID || apply.Env != "dev" || apply.Approver == nil || *apply.Approver != "policy" {
		t.Errorf("apply audit = %+v", apply)
	}
}

func slicesContains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestProdChangeWaitsForHumanApproval(t *testing.T) {
	h := start(t, "")
	var p proposal
	h.mustCall(t, "propose_k8s_scale", scaleArgs("prod", 4), &p)
	if p.Status != "pending" || !strings.Contains(p.NextStep, "devops-approve "+p.ChangeID) || !strings.Contains(p.NextStep, "Never run devops-approve yourself") {
		t.Fatalf("proposal = %+v", p)
	}

	msg := h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil)
	if !strings.Contains(msg, "waiting for human approval") {
		t.Fatalf("apply before approval: %q", msg)
	}
	for _, cmd := range h.cluster.commands() {
		if strings.Contains(cmd, " scale deployment/") && !strings.Contains(cmd, "--dry-run") {
			t.Fatalf("cluster was changed without approval: %s", cmd)
		}
	}

	var pending struct {
		Changes []struct {
			ChangeID string `json:"change_id"`
			Status   string `json:"status"`
		} `json:"changes"`
	}
	h.mustCall(t, "list_pending_changes", map[string]any{"env": "prod"}, &pending)
	if len(pending.Changes) != 1 || pending.Changes[0].ChangeID != p.ChangeID || pending.Changes[0].Status != "pending" {
		t.Errorf("pending = %+v", pending)
	}

	// devops-approve runs in another process, over the same change store.
	store, err := changes.OpenStore(h.cfg.ChangesDir())
	if err != nil {
		t.Fatal(err)
	}
	pol, err := server.LoadPolicy(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := changes.NewService(h.cfg, pol, store).Approve(p.ChangeID, changes.Reviewer{By: "alice@laptop", Note: "diff looks right"}); err != nil {
		t.Fatal(err)
	}

	var c change
	h.mustCall(t, "apply_change", map[string]any{"change_id": p.ChangeID}, &c)
	if c.Status != "applied" || c.Approval == nil || c.Approval.By != "alice@laptop" || c.Approval.Auto {
		t.Errorf("change = %+v", c)
	}
	if replicas, _ := h.cluster.state(); replicas != 4 {
		t.Errorf("replicas = %d", replicas)
	}
	entries := readAudit(t, h.auditPath)
	last := entries[len(entries)-1]
	if last.Tool != "apply_change" || last.Status != "ok" || last.Approver == nil || *last.Approver != "alice@laptop" {
		t.Errorf("last audit entry = %+v", last)
	}
}

func TestDeniedProposalsNeverTouchTheCluster(t *testing.T) {
	h := start(t, "")
	args := scaleArgs("dev", 4)
	args["namespace"] = "kube-system"
	msg := h.call(t, "propose_k8s_scale", args, nil)
	if !strings.Contains(msg, "denied by policy") || !strings.Contains(msg, "kube-system") {
		t.Errorf("kube-system: %q", msg)
	}
	// Scaling to zero is destructive, which prod (autonomy low) denies.
	msg = h.call(t, "propose_k8s_scale", scaleArgs("prod", 0), nil)
	if !strings.Contains(msg, "denied by policy") || !strings.Contains(msg, "destructive") {
		t.Errorf("scale to 0 in prod: %q", msg)
	}
	if calls := h.cluster.commands(); len(calls) != 0 {
		t.Errorf("denied calls reached the cluster: %v", calls)
	}
	for _, e := range readAudit(t, h.auditPath) {
		if e.Status != "denied" || e.Decision != "deny" {
			t.Errorf("audit entry = %+v", e)
		}
	}
}

func TestScaleToZeroNeedsApprovalEvenInDev(t *testing.T) {
	h := start(t, "")
	var p proposal
	h.mustCall(t, "propose_k8s_scale", scaleArgs("dev", 0), &p)
	if p.Status != "pending" || p.Risk != "destructive" || len(p.Warnings) == 0 {
		t.Errorf("proposal = %+v", p)
	}
}

func TestDriftIsCaughtBeforeApplying(t *testing.T) {
	h := start(t, "")
	var p proposal
	h.mustCall(t, "propose_k8s_scale", scaleArgs("dev", 4), &p)
	// Someone else changes the deployment between proposal and apply.
	h.cluster.mu.Lock()
	h.cluster.replicas, h.cluster.generation = 3, 8
	h.cluster.mu.Unlock()

	msg := h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil)
	if !strings.Contains(msg, "changed by someone else") || !strings.Contains(msg, "Nothing was applied") {
		t.Errorf("apply after drift: %q", msg)
	}
	if replicas, _ := h.cluster.state(); replicas != 3 {
		t.Errorf("replicas = %d, want the other change (3) untouched", replicas)
	}
	var c change
	h.mustCall(t, "get_change", map[string]any{"change_id": p.ChangeID}, &c)
	if c.Status != "failed" || !strings.Contains(c.Error, "generation 7, now 8") {
		t.Errorf("change = %+v", c)
	}
}

func TestCancelChange(t *testing.T) {
	h := start(t, "")
	var p proposal
	h.mustCall(t, "propose_k8s_scale", scaleArgs("prod", 3), &p)
	var c change
	h.mustCall(t, "cancel_change", map[string]any{"change_id": p.ChangeID, "reason": "superseded"}, &c)
	if c.Status != "cancelled" {
		t.Errorf("status = %s", c.Status)
	}
	var list struct {
		Count int `json:"count"`
	}
	h.mustCall(t, "list_pending_changes", map[string]any{}, &list)
	if list.Count != 0 {
		t.Errorf("pending count = %d", list.Count)
	}
	if msg := h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil); !strings.Contains(msg, "cancelled") {
		t.Errorf("apply cancelled: %q", msg)
	}
	if msg := h.call(t, "get_change", map[string]any{"change_id": "../../etc/passwd"}, nil); !strings.Contains(msg, "invalid change_id") {
		t.Errorf("bad id: %q", msg)
	}
}

func TestPolicyFileCanDenyReads(t *testing.T) {
	h := start(t, `
deny_always:
  - {namespace: hr, risks: [read, write, destructive], reason: "contains PII"}
`)
	msg := h.call(t, "k8s_get_pods", map[string]any{"env": "dev", "namespace": "hr"}, nil)
	if !strings.Contains(msg, "contains PII") {
		t.Errorf("read in hr: %q", msg)
	}
	h.mustCall(t, "k8s_get_pods", map[string]any{"env": "dev", "namespace": "demo"}, nil)
	if calls := h.cluster.commands(); len(calls) != 1 {
		t.Errorf("only the allowed read should reach the cluster: %v", calls)
	}
}

func TestAuditLogTool(t *testing.T) {
	h := start(t, "")
	var p proposal
	h.mustCall(t, "propose_k8s_scale", scaleArgs("dev", 4), &p)
	h.mustCall(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil)
	_ = h.call(t, "propose_k8s_scale", scaleArgs("prod", 0), nil) // denied

	var out struct {
		Count   int `json:"count"`
		Entries []struct {
			Tool     string `json:"tool"`
			Status   string `json:"status"`
			Approver string `json:"approver"`
		} `json:"entries"`
	}
	h.mustCall(t, "get_audit_log", map[string]any{"change_id": p.ChangeID}, &out)
	if out.Count != 2 || out.Entries[0].Tool != "apply_change" || out.Entries[0].Approver != "policy" || out.Entries[1].Tool != "propose_k8s_scale" {
		t.Errorf("history of %s = %+v", p.ChangeID, out)
	}
	h.mustCall(t, "get_audit_log", map[string]any{"status": "denied"}, &out)
	if out.Count != 1 || out.Entries[0].Tool != "propose_k8s_scale" {
		t.Errorf("denials = %+v", out)
	}
	if msg := h.call(t, "get_audit_log", map[string]any{"since": "yesterday"}, nil); !strings.Contains(msg, "invalid since") {
		t.Errorf("bad since: %q", msg)
	}
}
