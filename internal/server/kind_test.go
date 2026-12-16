//go:build kind

// End-to-end test of the change workflow against the kind lab's prod
// cluster: a bad rollout is rolled back only after a person approves it with
// the real devops-approve binary. Run `make lab-up`, then `make test-kind`.
package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"

	"github.com/dhruvdumra/deployment-harness/internal/approve"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/server"
	"github.com/dhruvdumra/deployment-harness/internal/tools/changetools"
	"github.com/dhruvdumra/deployment-harness/internal/tools/k8s"
)

const (
	prodContext = "kind-prod"
	goodImage   = "nginx:1.27-alpine"
	badImage    = "nginx:1.27-alpne" // the typo that never pulls
)

// Both environments point at the prod cluster: prod as configured in
// config/config.yaml (autonomy low), sandbox at autonomy high.
const e2eConfig = `
environments:
  prod:    {k8s_context: kind-prod, autonomy: low}
  sandbox: {k8s_context: kind-prod, autonomy: high}
`

const webManifest = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 2
  selector:
    matchLabels: {app: web}
  template:
    metadata:
      labels: {app: web}
    spec:
      containers:
        - name: nginx
          image: %s
          readinessProbe:
            httpGet: {path: /, port: 80}
            periodSeconds: 2
          resources:
            requests: {cpu: 10m, memory: 16Mi}
            limits: {memory: 64Mi}
`

type e2e struct {
	t       *testing.T
	h       *harness
	cfgPath string
	ns      string
}

func kubectl(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("kubectl", append([]string{"--context=" + prodContext}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("kubectl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func eventually(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(time.Second)
	}
}

// requireLab skips the test unless kubectl and the lab's prod context exist.
func requireLab(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl not installed")
	}
	out, err := exec.Command("kubectl", "config", "get-contexts", "--output=name").Output()
	if err != nil || !slices.Contains(strings.Fields(string(out)), prodContext) {
		t.Skipf("context %s not found; run `make lab-up` first", prodContext)
	}
}

// newNamespace creates a namespace that is deleted after the test.
func newNamespace(t *testing.T) string {
	t.Helper()
	ns := fmt.Sprintf("e2e-changes-%d", time.Now().UnixNano()%1_000_000_000)
	kubectl(t, "", "create", "namespace", ns)
	t.Cleanup(func() {
		_ = exec.Command("kubectl", "--context="+prodContext, "delete", "namespace", ns, "--wait=false").Run()
	})
	return ns
}

func startE2E(t *testing.T) *e2e {
	t.Helper()
	requireLab(t)
	return startServer(t, newNamespace(t), e2eConfig)
}

// startServer writes cfgYAML to a config file (which devops-approve reads
// too) and connects an MCP client to a server running the real kubectl.
func startServer(t *testing.T, ns, cfgYAML string) *e2e {
	t.Helper()
	root := t.TempDir()
	cfgPath := filepath.Join(root, "config", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, server.Options{Version: "e2e"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.MCP.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cs.Close()
		_ = ss.Wait()
	})
	return &e2e{t: t, h: &harness{cs: cs, srv: srv, cfg: cfg, auditPath: srv.AuditPath}, cfgPath: cfgPath, ns: ns}
}

// deployWeb deploys web at revision 1 (good image) and, if bad, rolls out
// revision 2 with the image typo.
func (e *e2e) deployWeb(ns string, bad bool) {
	e.t.Helper()
	kubectl(e.t, fmt.Sprintf(webManifest, goodImage), "--namespace="+ns, "apply", "--filename=-")
	eventually(e.t, "revision 1", time.Minute, func() bool { return e.revisionIn(ns) == "1" })
	if !bad {
		return
	}
	if nodesCanRunPods(e.t) {
		kubectl(e.t, "", "--namespace="+ns, "rollout", "status", "deployment/web", "--timeout=3m")
	}
	kubectl(e.t, fmt.Sprintf(webManifest, badImage), "--namespace="+ns, "apply", "--filename=-")
	eventually(e.t, "revision 2", time.Minute, func() bool { return e.revisionIn(ns) == "2" })
}

func (e *e2e) revisionIn(ns string) string {
	e.t.Helper()
	return kubectl(e.t, "", "--namespace="+ns, "get", "deployment/web",
		`--output=jsonpath={.metadata.annotations.deployment\.kubernetes\.io/revision}`)
}

func (e *e2e) jsonpath(path string) string {
	e.t.Helper()
	return kubectl(e.t, "", "--namespace="+e.ns, "get", "deployment/web", "--output=jsonpath="+path)
}

func (e *e2e) image() string { return e.jsonpath("{.spec.template.spec.containers[0].image}") }
func (e *e2e) revision() string {
	return e.jsonpath(`{.metadata.annotations.deployment\.kubernetes\.io/revision}`)
}
func (e *e2e) replicas() string { return e.jsonpath("{.spec.replicas}") }

// approve runs the real devops-approve binary the way a person would: in a
// terminal (a pseudo-terminal from script(1)), answering the prompt with
// answer.
func (e *e2e) approve(bin string, extraEnv []string, answer string, args ...string) (int, string) {
	e.t.Helper()
	argv := append([]string{bin}, append(args, "-config", e.cfgPath)...)
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("script", append([]string{"-q", "/dev/null"}, argv...)...)
	} else {
		quoted := make([]string, len(argv))
		for i, a := range argv {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		cmd = exec.Command("script", "-qec", strings.Join(quoted, " "), "/dev/null")
	}
	// A person's terminal: none of the variables agents set in their shells.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CLAUDECODE=") && !strings.HasPrefix(kv, "AI_AGENT=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	// The pseudo-terminal turns colour on, which splits "Approved <id>" with
	// escape codes; the tests match plain text.
	cmd.Env = append(cmd.Env, "NO_COLOR=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = strings.NewReader(answer)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode(), string(out)
		}
		e.t.Fatal(err)
	}
	return 0, string(out)
}

func buildApprove(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "devops-approve")
	out, err := exec.Command("go", "build", "-o", bin, "github.com/dhruvdumra/deployment-harness/cmd/devops-approve").CombinedOutput()
	if err != nil {
		t.Fatalf("building devops-approve: %v\n%s", err, out)
	}
	return bin
}

func nodesCanRunPods(t *testing.T) bool {
	out, err := exec.Command("kubectl", "--context="+prodContext, "get", "nodes", "--output=name").Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// TestKindProdRollbackNeedsHumanApproval is Phase 2's acceptance test: a
// rollback in prod is blocked until devops-approve is run.
func TestKindProdRollbackNeedsHumanApproval(t *testing.T) {
	e := startE2E(t)
	bin := buildApprove(t)

	// web is healthy at revision 1, then a rollout with a typo in the image
	// tag makes revision 2.
	e.deployWeb(e.ns, true)

	var hist k8s.RolloutHistoryOutput
	if msg := e.h.call(t, "k8s_rollout_history", map[string]any{"env": "prod", "namespace": e.ns, "deployment": "web"}, &hist); msg != "" {
		t.Fatal(msg)
	}
	if hist.LiveRevision != 2 || len(hist.Revisions) != 2 {
		t.Fatalf("history = %+v", hist)
	}

	// The agent proposes the rollback. Nothing changes yet.
	var p k8s.ProposalOutput
	if msg := e.h.call(t, "propose_k8s_rollback", map[string]any{
		"env": "prod", "namespace": e.ns, "deployment": "web",
		"reason": "revision 2 has image tag 1.27-alpne, which does not exist; revision 1 ran fine. " +
			"Blast radius: web only. Rollback: roll forward to revision 2's template.",
	}, &p); msg != "" {
		t.Fatal(msg)
	}
	if p.Status != "pending" || p.Risk != "write" ||
		!strings.Contains(p.Diff, "\n-    - image: "+badImage+"\n") || !strings.Contains(p.Diff, "\n+    - image: "+goodImage+"\n") {
		t.Fatalf("proposal = %+v", p)
	}

	// Applying is blocked until a person approves.
	msg := e.h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil)
	if !strings.Contains(msg, "waiting for human approval") || !strings.Contains(msg, "devops-approve "+p.ChangeID) {
		t.Fatalf("apply before approval: %q", msg)
	}
	if got := e.image(); got != badImage {
		t.Fatalf("image changed before approval: %s", got)
	}

	// devops-approve refuses to run from an agent's shell...
	code, out := e.approve(bin, []string{"CLAUDECODE=1"}, "y\n", p.ChangeID)
	if code != 1 || !strings.Contains(out, "inside an AI agent's session") {
		t.Fatalf("devops-approve in an agent shell: exit %d\n%s", code, out)
	}
	if msg := e.h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil); !strings.Contains(msg, "waiting for human approval") {
		t.Fatalf("apply after a refused approval: %q", msg)
	}

	// ...and works from a person's terminal. (Not when this test itself runs
	// under an AI agent: devops-approve rightly refuses then.)
	if name, _, found := approve.AgentAncestor(); found {
		t.Skipf("%s started this test, so devops-approve refuses to approve; run `make test-kind` in your own terminal", name)
	}
	code, out = e.approve(bin, nil, "y\n", p.ChangeID, "-m", "e2e: diff checked")
	if code != 0 || !strings.Contains(out, "Approved "+p.ChangeID) {
		t.Fatalf("devops-approve: exit %d\n%s", code, out)
	}

	var applied changetools.ChangeOutput
	if msg := e.h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, &applied); msg != "" {
		t.Fatal(msg)
	}
	if applied.Status != "applied" || applied.Approval == nil || applied.Approval.Auto ||
		!strings.Contains(applied.Approval.By, "@") || applied.Approval.Note != "e2e: diff checked" {
		t.Fatalf("applied = %+v (approval %+v)", applied, applied.Approval)
	}
	eventually(t, "the rollback", time.Minute, func() bool { return e.image() == goodImage && e.revision() == "3" })
	if nodesCanRunPods(t) {
		kubectl(t, "", "--namespace="+e.ns, "rollout", "status", "deployment/web", "--timeout=3m")
	}

	// Applying twice is refused.
	if msg := e.h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil); !strings.Contains(msg, "already applied") {
		t.Errorf("second apply: %q", msg)
	}

	// The audit log tells the whole story.
	var log changetools.AuditOutput
	if msg := e.h.call(t, "get_audit_log", map[string]any{"change_id": p.ChangeID}, &log); msg != "" {
		t.Fatal(msg)
	}
	var story []string
	for i := len(log.Entries) - 1; i >= 0; i-- { // oldest first
		en := log.Entries[i]
		story = append(story, en.Tool+":"+en.Status)
	}
	want := []string{"propose_k8s_rollback:ok", "apply_change:error", "apply_change:error",
		"devops-approve:ok", "apply_change:ok", "apply_change:error"}
	if !slices.Equal(story, want) {
		t.Errorf("audit trail = %v, want %v", story, want)
	}
}

func TestKindPolicyAndDrift(t *testing.T) {
	e := startE2E(t)
	e.deployWeb(e.ns, false)

	// Scaling to zero is destructive, which prod (autonomy low) denies.
	msg := e.h.call(t, "propose_k8s_scale", map[string]any{
		"env": "prod", "namespace": e.ns, "deployment": "web", "replicas": 0, "reason": "stop it",
	}, nil)
	if !strings.Contains(msg, "denied by policy") {
		t.Fatalf("scale to zero in prod: %q", msg)
	}

	// In sandbox (autonomy high) a scale is approved by policy and applies.
	var p k8s.ProposalOutput
	if msg := e.h.call(t, "propose_k8s_scale", map[string]any{
		"env": "sandbox", "namespace": e.ns, "deployment": "web", "replicas": 3, "reason": "more headroom",
	}, &p); msg != "" {
		t.Fatal(msg)
	}
	if p.Status != "approved" {
		t.Fatalf("sandbox scale = %+v", p)
	}
	if msg := e.h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil); msg != "" {
		t.Fatal(msg)
	}
	if got := e.replicas(); got != "3" {
		t.Fatalf("replicas = %s after the scale", got)
	}

	// A rollout restart.
	if msg := e.h.call(t, "propose_k8s_rollout_restart", map[string]any{
		"env": "sandbox", "namespace": e.ns, "deployment": "web", "reason": "pick up the new ConfigMap",
	}, &p); msg != "" {
		t.Fatal(msg)
	}
	if msg := e.h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil); msg != "" {
		t.Fatal(msg)
	}
	if got := e.jsonpath(`{.spec.template.metadata.annotations.kubectl\.kubernetes\.io/restartedAt}`); got == "" {
		t.Error("no restartedAt annotation after the restart")
	}

	// Someone scales the deployment after the proposal: applying must not
	// silently overwrite their change.
	if msg := e.h.call(t, "propose_k8s_scale", map[string]any{
		"env": "sandbox", "namespace": e.ns, "deployment": "web", "replicas": 1, "reason": "save resources",
	}, &p); msg != "" {
		t.Fatal(msg)
	}
	kubectl(t, "", "--namespace="+e.ns, "scale", "deployment/web", "--replicas=4")
	msg = e.h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, nil)
	if !strings.Contains(msg, "live state changed") {
		t.Fatalf("apply after drift: %q", msg)
	}
	if got := e.replicas(); got != "4" {
		t.Errorf("replicas = %s, want the 4 someone else set", got)
	}
	var c changetools.ChangeOutput
	if msg := e.h.call(t, "get_change", map[string]any{"change_id": p.ChangeID}, &c); msg != "" || c.Status != "failed" {
		t.Errorf("drifted change: %q %+v", msg, c)
	}
}

// TestKindLeastPrivilegeWriteContext runs every kind of change through a
// write context that holds only the rules in deploy/rbac/deployer.yaml,
// bound to a single namespace, so the shipped RBAC is known to be enough.
func TestKindLeastPrivilegeWriteContext(t *testing.T) {
	requireLab(t)
	ns, unbound := newNamespace(t), newNamespace(t)

	// The shipped ClusterRole's rules, granted in ns only.
	rules := deployerRules(t)
	objects := []map[string]any{
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": map[string]any{"name": "deployer", "namespace": ns}},
		{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": map[string]any{"name": "deployer", "namespace": ns}, "rules": rules},
		{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": map[string]any{"name": "deployer", "namespace": ns},
			"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "deployer"},
			"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "deployer", "namespace": ns}}},
	}
	var docs []string
	for _, o := range objects {
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, string(b))
	}
	kubectl(t, strings.Join(docs, "\n---\n"), "apply", "--filename=-")
	token := kubectl(t, "", "--namespace="+ns, "create", "token", "deployer", "--duration=1h")

	// A kubeconfig with the lab's admin credentials (for reads) and the
	// deployer's token (for changes).
	raw := kubectl(t, "", "config", "view", "--raw", "--minify", "--flatten", "--output=json")
	var lab struct {
		Clusters []map[string]any `json:"clusters"`
		Users    []map[string]any `json:"users"`
	}
	if err := json.Unmarshal([]byte(raw), &lab); err != nil || len(lab.Clusters) != 1 || len(lab.Users) != 1 {
		t.Fatalf("reading the lab kubeconfig: %v", err)
	}
	lab.Clusters[0]["name"], lab.Users[0]["name"] = "lab", "admin"
	kc, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Config",
		"clusters": lab.Clusters,
		"users":    []any{lab.Users[0], map[string]any{"name": "deployer", "user": map[string]any{"token": token}}},
		"contexts": []any{
			map[string]any{"name": "admin", "context": map[string]any{"cluster": "lab", "user": "admin"}},
			map[string]any{"name": "deployer", "context": map[string]any{"cluster": "lab", "user": "deployer"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kcPath, kc, 0o600); err != nil {
		t.Fatal(err)
	}

	e := startServer(t, ns, fmt.Sprintf(`
environments:
  lp: {k8s_context: admin, k8s_write_context: deployer, kubeconfig: %s, autonomy: high}
`, kcPath))
	e.deployWeb(ns, true)

	apply := func(tool string, args map[string]any) {
		t.Helper()
		args["env"], args["namespace"], args["deployment"], args["reason"] = "lp", ns, "web", "least-privilege e2e"
		var p k8s.ProposalOutput
		if msg := e.h.call(t, tool, args, &p); msg != "" {
			t.Fatalf("%s: %s", tool, msg)
		}
		for _, w := range p.Warnings {
			if strings.HasPrefix(w, "Could not") { // e.g. the autoscaler check lacked permission
				t.Errorf("%s: %s", tool, w)
			}
		}
		var c changetools.ChangeOutput
		if msg := e.h.call(t, "apply_change", map[string]any{"change_id": p.ChangeID}, &c); msg != "" || c.Status != "applied" {
			t.Fatalf("applying %s: %q %+v", tool, msg, c)
		}
	}
	apply("propose_k8s_rollback", map[string]any{})
	if got := e.image(); got != goodImage {
		t.Errorf("image after rollback = %s", got)
	}
	apply("propose_k8s_scale", map[string]any{"replicas": 3})
	if got := e.replicas(); got != "3" {
		t.Errorf("replicas = %s", got)
	}
	apply("propose_k8s_rollout_restart", map[string]any{})
	if got := e.jsonpath(`{.spec.template.metadata.annotations.kubectl\.kubernetes\.io/restartedAt}`); got == "" {
		t.Error("no restartedAt annotation after the restart")
	}

	// Outside the bound namespace the API server refuses, so nothing is
	// recorded.
	e.deployWeb(unbound, false)
	msg := e.h.call(t, "propose_k8s_scale", map[string]any{
		"env": "lp", "namespace": unbound, "deployment": "web", "replicas": 3, "reason": "outside the binding",
	}, nil)
	if !strings.Contains(msg, "forbidden") {
		t.Errorf("proposal outside the bound namespace: %q", msg)
	}
	var list changetools.ListOutput
	if msg := e.h.call(t, "list_pending_changes", map[string]any{"include_closed": true}, &list); msg != "" || list.Count != 3 {
		t.Errorf("changes recorded = %d (want the 3 applied ones): %q", list.Count, msg)
	}
}

// deployerRules reads the rules of the ClusterRole in deploy/rbac/deployer.yaml.
func deployerRules(t *testing.T) []any {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "deploy", "rbac", "deployer.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			t.Fatalf("no ClusterRole in deployer.yaml: %v", err)
		}
		if doc["kind"] == "ClusterRole" {
			rules, _ := doc["rules"].([]any)
			if len(rules) == 0 {
				t.Fatal("the ClusterRole has no rules")
			}
			return rules
		}
	}
}
