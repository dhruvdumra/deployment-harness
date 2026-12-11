package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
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

const changeConfig = `
environments:
  dev:  {k8s_context: kind-dev, autonomy: high}
  prod: {k8s_context: kind-prod, k8s_write_context: prod-deployer, autonomy: low}
limits: {max_replicas: 20}
`

// routes answers kubectl commands by prefix (the part after --context and
// --request-timeout). Unknown commands fail loudly.
type routes map[string]func() *executor.Result

func (r routes) runner() *fakeRunner {
	return &fakeRunner{respond: func(argv []string) (*executor.Result, error) {
		cmd := strings.Join(argv[3:], " ")
		if strings.HasPrefix(cmd, "rollout restart") && strings.Contains(cmd, "--dry-run") {
			// As real kubectl: rollout restart has no dry run.
			return &executor.Result{ExitCode: 1, Stderr: "error: unknown flag: --dry-run"}, nil
		}
		best := ""
		for prefix := range r {
			if strings.HasPrefix(cmd, prefix) && len(prefix) > len(best) {
				best = prefix
			}
		}
		if best == "" {
			return &executor.Result{ExitCode: 1, Stderr: "unexpected command: " + cmd}, nil
		}
		return r[best](), nil
	}}
}

func out(s string) func() *executor.Result {
	return func() *executor.Result { return &executor.Result{Stdout: s} }
}

func fail(stderr string) func() *executor.Result {
	return func() *executor.Result { return &executor.Result{ExitCode: 1, Stderr: stderr} }
}

func newChangeTools(t *testing.T, r *fakeRunner) (*Tools, *toolkit.Toolkit) {
	t.Helper()
	cfg, err := config.Parse([]byte(changeConfig))
	if err != nil {
		t.Fatal(err)
	}
	al, err := audit.New(filepath.Join(t.TempDir(), "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := changes.OpenStore(filepath.Join(t.TempDir(), "changes"))
	if err != nil {
		t.Fatal(err)
	}
	pol := policy.Default()
	tk := &toolkit.Toolkit{
		Server: mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil),
		Config: cfg, Runner: r, Audit: al, Policy: pol,
		Changes: changes.NewService(cfg, pol, store),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	tools := New(tk)
	tools.now = func() time.Time { return testNow }
	registerProposals(tk, tools)
	return tools, tk
}

const deploymentWeb = `{
  "metadata": {"name": "web", "namespace": "demo", "uid": "dep-uid", "generation": 5,
    "annotations": {"deployment.kubernetes.io/revision": "3"}},
  "spec": {
    "replicas": 2,
    "selector": {"matchLabels": {"app": "web"}},
    "strategy": {"type": "RollingUpdate", "rollingUpdate": {"maxSurge": 1, "maxUnavailable": "0"}},
    "template": {
      "metadata": {"labels": {"app": "web"}, "annotations": {"kubectl.kubernetes.io/restartedAt": "2026-12-01T10:00:00Z"}},
      "spec": {"containers": [{"name": "web", "image": "nginx:1.27-alpne", "ports": [{"containerPort": 80}]}]}
    }
  },
  "status": {"readyReplicas": 2}
}`

func rs(name, uid, owner, revision, image, extraAnnotations string) string {
	return `{"metadata": {"name": "` + name + `", "uid": "` + uid + `", "creationTimestamp": "2026-12-09T12:00:00Z",
	  "annotations": {"deployment.kubernetes.io/revision": "` + revision + `"` + extraAnnotations + `},
	  "ownerReferences": [{"uid": "` + owner + `"}]},
	"spec": {"template": {
	  "metadata": {"labels": {"app": "web", "pod-template-hash": "` + uid + `"}, "annotations": {"kubectl.kubernetes.io/restartedAt": "2026-12-01T10:00:00Z"}},
	  "spec": {"containers": [{"name": "web", "image": "` + image + `", "ports": [{"containerPort": 80}]}]}}},
	"status": {"replicas": 1}}`
}

var replicaSetsWeb = `{"items": [` + strings.Join([]string{
	rs("web-111", "rs-1", "dep-uid", "1", "nginx:1.26-alpine", ""),
	rs("web-222", "rs-2", "dep-uid", "2", "nginx:1.27-alpine", `, "kubernetes.io/change-cause": "bump nginx to 1.27"`),
	rs("web-333", "rs-3", "dep-uid", "3", "nginx:1.27-alpne", ""),
	rs("other-999", "rs-9", "other-uid", "7", "busybox", ""), // another deployment's
}, ",") + `]}`

func webRoutes() routes {
	return routes{
		"get deployment web --namespace=demo":                         out(deploymentWeb),
		"get replicasets --namespace=demo --selector=app=web":         out(replicaSetsWeb),
		"get horizontalpodautoscalers --namespace=demo":               out(`{"items": []}`),
		"rollout undo deployment/web --namespace=demo --to-revision=": out("deployment.apps/web rolled back"),
		"rollout restart deployment/web --namespace=demo":             out("deployment.apps/web restarted"),
		"patch deployment/web --namespace=demo --type=strategic":      out("deployment.apps/web patched (server dry run)"),
		"scale deployment/web --namespace=demo":                       out("deployment.apps/web scaled"),
		"get replicaset web-222 --namespace=demo":                     out(rs("web-222", "rs-2", "dep-uid", "2", "nginx:1.27-alpine", "")),
	}
}

const why = "frontend pods fail to pull nginx:1.27-alpne since revision 3; revision 2 was healthy"

func TestProposeRollbackDefaultsToPreviousRevision(t *testing.T) {
	r := webRoutes().runner()
	tools, tk := newChangeTools(t, r)
	got, err := tools.ProposeRollback(context.Background(), ProposeRollbackInput{Env: "prod", Namespace: "demo", Deployment: "web", Reason: why})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "pending" || got.Risk != "write" {
		t.Errorf("status=%s risk=%s", got.Status, got.Risk)
	}
	wantSummary := "Roll back deployment demo/web in prod from revision 3 to revision 2 (images web=nginx:1.27-alpne → web=nginx:1.27-alpine)"
	if got.Summary != wantSummary {
		t.Errorf("summary = %q", got.Summary)
	}
	for _, want := range []string{
		"--- deployment demo/web pod template (live, revision 3)",
		"+++ deployment demo/web pod template (revision 2)",
		"-    - image: nginx:1.27-alpne",
		"+    - image: nginx:1.27-alpine",
	} {
		if !strings.Contains(got.Diff, want) {
			t.Errorf("diff lacks %q:\n%s", want, got.Diff)
		}
	}
	if strings.Contains(got.Diff, "pod-template-hash") {
		t.Errorf("diff shows controller-managed labels:\n%s", got.Diff)
	}
	if !strings.Contains(got.Undo, "to_revision=3") {
		t.Errorf("undo = %q", got.Undo)
	}
	if !strings.Contains(strings.Join(got.Warnings, "\n"), `change-cause "bump nginx to 1.27"`) {
		t.Errorf("warnings = %v", got.Warnings)
	}
	// Everything a change does uses prod's write context.
	dry := r.last(t).argv
	if !hasArg(dry, "--context=prod-deployer") || !hasArg(dry, "--to-revision=2") || !hasArg(dry, "--dry-run=server") {
		t.Errorf("dry run argv = %v", dry)
	}

	c, err := tk.Changes.Get(got.ChangeID)
	if err != nil {
		t.Fatal(err)
	}
	var pre deploymentState
	if err := json.Unmarshal(c.Preconditions, &pre); err != nil {
		t.Fatal(err)
	}
	if c.Context != "prod-deployer" || pre != (deploymentState{UID: "dep-uid", Generation: 5, Replicas: 2, Revision: 3, TargetReplicaSet: "web-222", TargetReplicaSetUID: "rs-2"}) {
		t.Errorf("stored change: context=%s pre=%+v", c.Context, pre)
	}
}

func TestRollbackApplyRechecksRevisionAndReplicaSet(t *testing.T) {
	ctx := context.Background()
	r := webRoutes().runner()
	tools, tk := newChangeTools(t, r)
	got, err := tools.ProposeRollback(ctx, ProposeRollbackInput{Env: "prod", Namespace: "demo", Deployment: "web", Reason: why})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tk.Changes.Approve(got.ChangeID, changes.Reviewer{By: "alice"}); err != nil {
		t.Fatal(err)
	}
	c, err := tk.Changes.Apply(ctx, got.ChangeID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != changes.StatusApplied || c.Result != "deployment.apps/web rolled back" {
		t.Errorf("change = %+v", c)
	}
	argv := r.last(t).argv
	want := []string{"kubectl", "--context=prod-deployer", "--request-timeout=120s", "rollout", "undo", "deployment/web", "--namespace=demo", "--to-revision=2"}
	if strings.Join(argv, " ") != strings.Join(want, " ") {
		t.Errorf("apply argv = %v", argv)
	}
}

func TestRollbackDriftCases(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(routes)
		want   string
	}{
		{"a newer rollout happened", func(r routes) {
			r["get deployment web --namespace=demo"] = out(strings.Replace(strings.Replace(deploymentWeb, `"generation": 5`, `"generation": 6`, 1), `revision": "3"`, `revision": "4"`, 1))
		}, "generation 5, now 6"},
		{"target revision was garbage-collected", func(r routes) {
			r["get replicaset web-222 --namespace=demo"] = fail(`Error from server (NotFound): replicasets.apps "web-222" not found`)
		}, "revision 2 (ReplicaSet web-222) no longer exists"},
		{"replicaset now holds another revision", func(r routes) {
			r["get replicaset web-222 --namespace=demo"] = out(rs("web-222", "rs-2", "dep-uid", "4", "nginx:1.27-alpine", ""))
		}, "no longer holds revision 2"},
		{"deployment was re-created", func(r routes) {
			r["get deployment web --namespace=demo"] = out(strings.Replace(deploymentWeb, "dep-uid", "dep-uid-new", 1))
		}, "deleted and re-created"},
		{"deployment is gone", func(r routes) {
			r["get deployment web --namespace=demo"] = fail(`Error from server (NotFound): deployments.apps "web" not found`)
		}, "no longer exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rt := webRoutes()
			tools, tk := newChangeTools(t, rt.runner())
			got, err := tools.ProposeRollback(ctx, ProposeRollbackInput{Env: "prod", Namespace: "demo", Deployment: "web", Reason: why})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tk.Changes.Approve(got.ChangeID, changes.Reviewer{By: "alice"}); err != nil {
				t.Fatal(err)
			}
			tc.change(rt)
			c, err := tk.Changes.Apply(ctx, got.ChangeID)
			if err == nil || !strings.Contains(err.Error(), tc.want) || c.Status != changes.StatusFailed {
				t.Errorf("status=%s err=%v", c.Status, err)
			}
		})
	}
}

func TestRollbackRevisionChoices(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		to      int64
		mutate  func(routes)
		wantErr string
		check   func(t *testing.T, got ProposalOutput)
	}{
		{name: "explicit older revision warns about skipping", to: 1, check: func(t *testing.T, got ProposalOutput) {
			if !strings.Contains(strings.Join(got.Warnings, "\n"), "skips revision(s) 2") {
				t.Errorf("warnings = %v", got.Warnings)
			}
		}},
		{name: "unknown revision lists the real ones", to: 9, wantErr: "revision 9 not found; deployment demo/web has revisions 3, 2, 1 (live: 3)"},
		{name: "live revision", to: 3, wantErr: "revision 3 is already live"},
		{name: "same template", to: 2, mutate: func(r routes) {
			r["get replicasets --namespace=demo --selector=app=web"] = out(`{"items": [` +
				rs("web-222", "rs-2", "dep-uid", "2", "nginx:1.27-alpne", "") + "," + rs("web-333", "rs-3", "dep-uid", "3", "nginx:1.27-alpne", "") + `]}`)
		}, wantErr: "same pod template"},
		{name: "no history", mutate: func(r routes) {
			r["get replicasets --namespace=demo --selector=app=web"] = out(`{"items": [` + rs("web-333", "rs-3", "dep-uid", "3", "nginx:1.27-alpne", "") + `]}`)
		}, wantErr: "no revision before the live one"},
		{name: "paused", mutate: func(r routes) {
			r["get deployment web --namespace=demo"] = out(strings.Replace(deploymentWeb, `"replicas": 2,`, `"replicas": 2, "paused": true,`, 1))
		}, wantErr: "paused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := webRoutes()
			if tc.mutate != nil {
				tc.mutate(rt)
			}
			tools, _ := newChangeTools(t, rt.runner())
			got, err := tools.ProposeRollback(ctx, ProposeRollbackInput{Env: "prod", Namespace: "demo", Deployment: "web", ToRevision: tc.to, Reason: why})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, got)
		})
	}
}

func TestProposeRestart(t *testing.T) {
	ctx := context.Background()
	r := webRoutes().runner()
	tools, tk := newChangeTools(t, r)
	got, err := tools.ProposeRestart(ctx, ProposeRestartInput{Env: "dev", Namespace: "demo", Deployment: "web", Reason: "pick up the rotated TLS certificate mounted from a Secret"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "approved" { // dev: autonomy high
		t.Errorf("status = %s", got.Status)
	}
	if !strings.Contains(got.Summary, "rolling update: max surge 1, max unavailable 0") {
		t.Errorf("summary = %q", got.Summary)
	}
	if !strings.Contains(got.Diff, `-        kubectl.kubernetes.io/restartedAt: "2026-12-01T10:00:00Z"`) ||
		!strings.Contains(got.Diff, "+        kubectl.kubernetes.io/restartedAt: <time of apply>") {
		t.Errorf("diff:\n%s", got.Diff)
	}
	dry := strings.Join(r.last(t).argv[3:], " ")
	if !strings.HasPrefix(dry, `patch deployment/web --namespace=demo --type=strategic --patch={"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":"`) ||
		!strings.HasSuffix(dry, `"}}}}} --dry-run=server`) {
		t.Errorf("dry run = %s", dry)
	}
	if _, err := tk.Changes.Apply(ctx, got.ChangeID); err != nil {
		t.Fatal(err)
	}
	if argv := strings.Join(r.last(t).argv[3:], " "); argv != "rollout restart deployment/web --namespace=demo" {
		t.Errorf("apply argv = %s", argv)
	}

	recreate := webRoutes()
	recreate["get deployment web --namespace=demo"] = out(strings.Replace(strings.Replace(deploymentWeb,
		`"type": "RollingUpdate", "rollingUpdate": {"maxSurge": 1, "maxUnavailable": "0"}`, `"type": "Recreate"`, 1),
		`"readyReplicas": 2`, `"readyReplicas": 0`, 1))
	tools, _ = newChangeTools(t, recreate.runner())
	got, err = tools.ProposeRestart(ctx, ProposeRestartInput{Env: "dev", Namespace: "demo", Deployment: "web", Reason: "x"})
	if err != nil {
		t.Fatal(err)
	}
	w := strings.Join(got.Warnings, "\n")
	if !strings.Contains(got.Summary, "all at once (Recreate strategy)") || !strings.Contains(w, "Recreate strategy") || !strings.Contains(w, "does not fix crash loops") {
		t.Errorf("summary=%q warnings=%v", got.Summary, got.Warnings)
	}
}

func TestProposeScaleWarnings(t *testing.T) {
	ctx := context.Background()
	rt := webRoutes()
	rt["get horizontalpodautoscalers --namespace=demo"] = out(`{"items": [{"metadata": {"name": "web-hpa"},
		"spec": {"scaleTargetRef": {"kind": "Deployment", "name": "web"}, "minReplicas": 2, "maxReplicas": 10}}]}`)
	tools, _ := newChangeTools(t, rt.runner())
	got, err := tools.ProposeScale(ctx, ProposeScaleInput{Env: "dev", Namespace: "demo", Deployment: "web", Replicas: 5, Reason: "load test"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(got.Warnings, "\n"), "HorizontalPodAutoscaler web-hpa manages this deployment's replicas (min 2, max 10)") {
		t.Errorf("warnings = %v", got.Warnings)
	}

	rt["get horizontalpodautoscalers --namespace=demo"] = fail(`Error from server (Forbidden): horizontalpodautoscalers.autoscaling is forbidden`)
	tools, _ = newChangeTools(t, rt.runner())
	got, err = tools.ProposeScale(ctx, ProposeScaleInput{Env: "dev", Namespace: "demo", Deployment: "web", Replicas: 5, Reason: "load test"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(got.Warnings, "\n"), "Could not check for a HorizontalPodAutoscaler") {
		t.Errorf("warnings = %v", got.Warnings)
	}
}

func TestProposeScaleRejections(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		in      ProposeScaleInput
		mutate  func(routes)
		wantErr string
		noCalls bool
	}{
		{name: "too many replicas", in: ProposeScaleInput{Replicas: 21}, wantErr: "between 0 and 20", noCalls: true},
		{name: "negative", in: ProposeScaleInput{Replicas: -1}, wantErr: "between 0 and 20", noCalls: true},
		{name: "no change", in: ProposeScaleInput{Replicas: 2}, wantErr: "already has 2 replicas"},
		{name: "missing reason", in: ProposeScaleInput{Replicas: 3, Reason: " "}, wantErr: "reason is required", noCalls: true},
		{name: "reason too long", in: ProposeScaleInput{Replicas: 3, Reason: strings.Repeat("x", 2001)}, wantErr: "too long", noCalls: true},
		{name: "flag injection", in: ProposeScaleInput{Replicas: 3, Deployment: "--all"}, wantErr: "invalid deployment", noCalls: true},
		{name: "protected namespace", in: ProposeScaleInput{Replicas: 3, Namespace: "kube-system"}, wantErr: "denied by policy", noCalls: true},
		{name: "not found", in: ProposeScaleInput{Replicas: 3}, mutate: func(r routes) {
			r["get deployment web --namespace=demo"] = fail(`Error from server (NotFound): deployments.apps "web" not found`)
		}, wantErr: `deployment "web" not found in namespace "demo"`},
		{name: "dry run rejected", in: ProposeScaleInput{Replicas: 3}, mutate: func(r routes) {
			r["scale deployment/web --namespace=demo"] = fail(`Error from server (Forbidden): deployments.apps "web" is forbidden: User "agent" cannot patch resource "deployments/scale"`)
		}, wantErr: "rejected this change in a server-side dry run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := webRoutes()
			if tc.mutate != nil {
				tc.mutate(rt)
			}
			r := rt.runner()
			tools, tk := newChangeTools(t, r)
			in := tc.in
			in.Env = "dev"
			in.Namespace = cmpOr(in.Namespace, "demo")
			in.Deployment = cmpOr(in.Deployment, "web")
			if in.Reason == "" {
				in.Reason = "testing"
			}
			_, err := tools.ProposeScale(ctx, in)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
			if tc.noCalls && len(r.calls) != 0 {
				t.Errorf("runner was called: %v", r.calls)
			}
			if all, _ := tk.Changes.List(changes.Filter{}); len(all) != 0 {
				t.Errorf("a rejected proposal was recorded")
			}
		})
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func TestScaleToZeroIsDestructive(t *testing.T) {
	tools, _ := newChangeTools(t, webRoutes().runner())
	_, err := tools.ProposeScale(context.Background(), ProposeScaleInput{Env: "prod", Namespace: "demo", Deployment: "web", Replicas: 0, Reason: "stop it"})
	var denied *policy.DeniedError
	if !errors.As(err, &denied) || denied.Decision.Risk != policy.RiskDestructive {
		t.Fatalf("prod (low) denies destructive: %v", err)
	}
	got, err := tools.ProposeScale(context.Background(), ProposeScaleInput{Env: "dev", Namespace: "demo", Deployment: "web", Replicas: 0, Reason: "stop it"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "pending" || got.Risk != "destructive" {
		t.Errorf("dev (high) needs approval for destructive: %+v", got)
	}
}

func TestWriteContextChangeIsDrift(t *testing.T) {
	ctx := context.Background()
	tools, tk := newChangeTools(t, webRoutes().runner())
	got, err := tools.ProposeScale(ctx, ProposeScaleInput{Env: "dev", Namespace: "demo", Deployment: "web", Replicas: 3, Reason: "more capacity"})
	if err != nil {
		t.Fatal(err)
	}
	env := tk.Config.Environments["dev"]
	env.K8sContext = "some-other-cluster"
	tk.Config.Environments["dev"] = env
	if _, err := tk.Changes.Apply(ctx, got.ChangeID); err == nil || !strings.Contains(err.Error(), `now uses kubectl context "some-other-cluster"`) {
		t.Errorf("err = %v", err)
	}
}

func TestRolloutHistory(t *testing.T) {
	r := webRoutes().runner()
	tools, _ := newChangeTools(t, r)
	got, err := tools.RolloutHistory(context.Background(), RolloutHistoryInput{Env: "prod", Namespace: "demo", Deployment: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if got.LiveRevision != 3 || len(got.Revisions) != 3 {
		t.Fatalf("history = %+v", got)
	}
	first, second := got.Revisions[0], got.Revisions[1]
	if first.Revision != 3 || !first.Live || first.Images[0] != "web=nginx:1.27-alpne" || first.Age != "1d" {
		t.Errorf("newest = %+v", first)
	}
	if second.Revision != 2 || second.Live || second.ChangeCause != "bump nginx to 1.27" || second.Pods != 1 {
		t.Errorf("second = %+v", second)
	}
	// Reads use the read context, not the write context.
	if !hasArg(r.last(t).argv, "--context=kind-prod") {
		t.Errorf("argv = %v", r.last(t).argv)
	}
}
