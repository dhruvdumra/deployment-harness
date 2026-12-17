package terraform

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
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

// Plans as `terraform show -json` prints them.
const (
	planCreateUpdate = `{"format_version":"1.2","resource_changes":[
		{"address":"terraform_data.a","mode":"managed","type":"terraform_data","change":{"actions":["create"]}},
		{"address":"terraform_data.b","mode":"managed","type":"terraform_data","change":{"actions":["update"]}},
		{"address":"terraform_data.c","mode":"managed","type":"terraform_data","change":{"actions":["no-op"]}},
		{"address":"data.x.y","mode":"data","type":"x","change":{"actions":["read"]}}],
		"output_changes":{"id":{"actions":["update"]},"same":{"actions":["no-op"]}}}`
	planDestroy = `{"format_version":"1.2","resource_changes":[
		{"address":"aws_db_instance.main","mode":"managed","type":"aws_db_instance","change":{"actions":["delete","create"]}},
		{"address":"aws_s3_bucket.logs","mode":"managed","type":"aws_s3_bucket","action_reason":"delete_because_no_resource_config","change":{"actions":["delete"]}}],
		"resource_drift":[{"address":"aws_s3_bucket.logs","mode":"managed","change":{"actions":["update"]}}]}`
)

type call struct {
	argv []string
	env  []string
}

// fakeTF plays Terraform: plan writes a plan file, show prints planJSON.
type fakeTF struct {
	mu       sync.Mutex
	calls    []call
	planJSON string
	planExit int // 0: no changes, 2: changes
	applyErr string
	failInit bool
	noState  bool
}

func (f *fakeTF) Run(_ context.Context, argv []string, opts executor.Options) (*executor.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{argv: argv, env: opts.Env})
	f.mu.Unlock()
	args := argv[2:] // after the binary and -chdir
	res := &executor.Result{Argv: argv}
	switch {
	case args[0] == "init":
		if f.failInit {
			res.ExitCode, res.Stderr = 1, "Error: Backend initialization required"
		}
	case args[0] == "plan":
		for _, a := range args {
			if out, ok := strings.CutPrefix(a, "-out="); ok {
				if err := os.WriteFile(out, []byte("PLAN "+f.planJSON), 0o644); err != nil {
					return nil, err
				}
			}
		}
		res.ExitCode = f.planExit
	case args[0] == "show" && args[1] == "-json":
		res.Stdout = f.planJSON
	case args[0] == "show":
		res.Stdout = "\x1b[1mTerraform will perform the following actions:\x1b[0m\n  # terraform_data.a will be created\n"
	case args[0] == "apply":
		if f.applyErr != "" {
			res.ExitCode, res.Stderr = 1, f.applyErr
		} else {
			res.Stdout = "terraform_data.a: Creating...\n\nApply complete! Resources: 1 added, 1 changed, 0 destroyed.\n\n" +
				"Outputs:\n\nendpoint = \"db.internal:5432\"\n"
		}
	case args[0] == "state" && args[1] == "list" && f.noState:
		res.ExitCode, res.Stderr = 1, "No state file was found!\n\nState management commands require a state file."
	case args[0] == "state" && args[1] == "list":
		res.Stdout = "aws_instance.web\nmodule.vpc.aws_subnet.a[\"x\"]\n"
	case args[0] == "state" && args[1] == "show":
		res.Stdout = "# aws_instance.web:\nresource \"aws_instance\" \"web\" {\n    ami = \"ami-123\"\n}\n"
	}
	return res, nil
}

func (f *fakeTF) find(sub string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if slices.Contains(c.argv, sub) {
			out = append(out, c)
		}
	}
	return out
}

type lab struct {
	root string
	tf   *fakeTF
	t    *Tools
	svc  *changes.Service
}

func newLab(t *testing.T) *lab {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"infra/dev/.terraform", "infra/prod/.terraform", "infra/fresh"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Parse([]byte(`
environments:
  dev:  {k8s_context: d, autonomy: high, aws_profile: dev-admin, terraform_dirs: [infra/dev, infra/fresh]}
  prod: {k8s_context: p, autonomy: low, terraform_dirs: [infra/prod]}
  qa:   {k8s_context: q}
modules: {terraform: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Root = root
	cfg.Changes.Dir = filepath.Join(root, "state", "changes")
	store, err := changes.OpenStore(cfg.ChangesDir())
	if err != nil {
		t.Fatal(err)
	}
	pol := policy.Default()
	svc := changes.NewService(cfg, pol, store)
	al, err := audit.New(filepath.Join(root, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	tf := &fakeTF{planJSON: planCreateUpdate, planExit: 2}
	tk := &toolkit.Toolkit{
		Server: mcp.NewServer(&mcp.Implementation{Name: "t", Version: "v"}, nil), Config: cfg, Runner: tf,
		Audit: al, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Policy: pol, Changes: svc,
	}
	Register(tk)
	return &lab{root: root, tf: tf, t: New(tk), svc: svc}
}

var ctx = context.Background()

func plans(t *testing.T, l *lab) []string {
	t.Helper()
	entries, _ := os.ReadDir(l.t.plansDir())
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func isInvalid(err error) bool {
	var ie *toolkit.InputError
	return errors.As(err, &ie)
}

func TestPlanPreview(t *testing.T) {
	l := newLab(t)
	out, err := l.t.Plan(ctx, PlanInput{Env: "dev", Dir: "infra/dev"})
	if err != nil {
		t.Fatal(err)
	}
	if !out.HasChanges || out.Summary != "1 to add, 1 to change, 0 to destroy" || out.Changes.Creates[0] != "terraform_data.a" {
		t.Errorf("out = %+v", out)
	}
	if strings.Contains(out.Plan, "\x1b") || !strings.Contains(out.Plan, "will be created") {
		t.Errorf("plan text %q", out.Plan)
	}
	if !slices.Equal(out.Changes.OutputsChanged, []string{"id"}) {
		t.Errorf("outputs %v", out.Changes.OutputsChanged)
	}
	plan := l.tf.find("plan")[0]
	for _, want := range []string{"terraform", "-chdir=" + filepath.Join(l.root, "infra/dev"), "-input=false", "-detailed-exitcode", "-lock=false"} {
		if !slices.Contains(plan.argv, want) {
			t.Errorf("plan argv %v lacks %s", plan.argv, want)
		}
	}
	if !slices.Contains(plan.env, "AWS_PROFILE=dev-admin") || !slices.Contains(plan.env, "TF_IN_AUTOMATION=1") {
		t.Errorf("env %v", plan.env)
	}
	if len(plans(t, l)) != 0 {
		t.Error("a preview must not leave a plan in the change store")
	}
	if len(l.tf.find("init")) != 0 {
		t.Error("an initialized root module must not be re-initialized")
	}

	l.tf.planExit = 0
	if out, err = l.t.Plan(ctx, PlanInput{Env: "prod"}); err != nil || out.HasChanges || !strings.Contains(out.Summary, "No changes") {
		t.Errorf("no-change plan: %+v %v", out, err)
	}
}

func TestDirsAndTargetsAreValidated(t *testing.T) {
	l := newLab(t)
	n := len(l.tf.calls)
	for name, in := range map[string]PlanInput{
		"dir of another env": {Env: "dev", Dir: "infra/prod"},
		"unlisted dir":       {Env: "dev", Dir: "infra"},
		"traversal":          {Env: "dev", Dir: "infra/dev/../prod"},
		"ambiguous dir":      {Env: "dev"},
		"env without dirs":   {Env: "qa"},
		"unknown env":        {Env: "nope"},
		"flag as target":     {Env: "prod", Targets: []string{"-destroy"}},
		"space in target":    {Env: "prod", Targets: []string{"a b"}},
		"var injection":      {Env: "prod", Targets: []string{"x", "-var=a=b"}},
	} {
		if _, err := l.t.Plan(ctx, in); !isInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(l.tf.calls) != n {
		t.Errorf("invalid input ran terraform: %v", l.tf.calls[n:])
	}
	if _, err := l.t.Plan(ctx, PlanInput{Env: "prod", Targets: []string{`module.vpc.aws_subnet.a["x"]`}}); err != nil {
		t.Errorf("a valid target: %v", err)
	}
	if p := l.tf.find("plan"); !slices.Contains(p[len(p)-1].argv, `-target=module.vpc.aws_subnet.a["x"]`) {
		t.Errorf("target argv %v", p[len(p)-1].argv)
	}
}

func TestInitWhenNeeded(t *testing.T) {
	l := newLab(t)
	if _, err := l.t.Plan(ctx, PlanInput{Env: "dev", Dir: "infra/fresh"}); err != nil {
		t.Fatal(err)
	}
	inits := l.tf.find("init")
	if len(inits) != 1 || !slices.Contains(inits[0].argv, "-lockfile=readonly") {
		t.Errorf("init %v", inits)
	}
	l.tf.failInit = true
	l2 := newLab(t)
	l2.tf.failInit = true
	if _, err := l2.t.Plan(ctx, PlanInput{Env: "dev", Dir: "infra/fresh"}); err == nil || !strings.Contains(err.Error(), "a person should run `terraform init`") {
		t.Errorf("failed init: %v", err)
	}
}

func TestProposeAndApply(t *testing.T) {
	l := newLab(t)
	out, err := l.t.ProposeApply(ctx, ProposeApplyInput{Env: "dev", Dir: "infra/dev", Reason: "add the new bucket"})
	if err != nil {
		t.Fatal(err)
	}
	// dev has autonomy high: a non-destructive apply is approved by policy.
	if out.Status != "approved" || out.Risk != "write" || !strings.Contains(out.Summary, "1 to add, 1 to change, 0 to destroy") {
		t.Errorf("out = %+v", out)
	}
	if plan := l.tf.find("plan")[0]; slices.Contains(plan.argv, "-lock=false") {
		t.Error("a plan to apply must take the state lock")
	}
	saved := plans(t, l)
	if len(saved) != 1 {
		t.Fatalf("saved plans %v", saved)
	}
	if fi, _ := os.Stat(filepath.Join(l.t.plansDir(), saved[0])); fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("plan file mode %v: plans can hold secrets", fi.Mode().Perm())
	}

	c, err := l.svc.Apply(ctx, out.ChangeID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != changes.StatusApplied || c.Result != "Apply complete! Resources: 1 added, 1 changed, 0 destroyed." {
		t.Errorf("applied %+v", c)
	}
	apply := l.tf.find("apply")
	if len(apply) != 1 || apply[0].argv[len(apply[0].argv)-1] != filepath.Join(l.t.plansDir(), saved[0]) {
		t.Errorf("apply must apply the saved plan: %v", apply)
	}
	if len(plans(t, l)) != 0 {
		t.Error("the plan file must be removed after applying")
	}
}

func TestDestructivePlans(t *testing.T) {
	l := newLab(t)
	l.tf.planJSON = planDestroy
	out, err := l.t.ProposeApply(ctx, ProposeApplyInput{Env: "dev", Dir: "infra/dev", Reason: "remove the old log bucket"})
	if err != nil {
		t.Fatal(err)
	}
	// Destroy detection: the risk is raised, so even dev needs a person.
	if out.Risk != "destructive" || out.Status != "pending" || out.Changes.Delete != 1 || out.Changes.Replace != 1 {
		t.Errorf("out = %+v", out)
	}
	w := strings.Join(out.Warnings, "\n")
	for _, want := range []string{"DESTROYS 1", "aws_s3_bucket.logs (no_resource_config)", "REPLACES 1", "aws_db_instance.main", "changed outside Terraform"} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings lack %q:\n%s", want, w)
		}
	}
	if _, err := l.svc.Apply(ctx, out.ChangeID); err == nil || !strings.Contains(err.Error(), "waiting for human approval") {
		t.Errorf("apply before approval: %v", err)
	}

	// prod (autonomy low) denies destructive changes: nothing is recorded.
	before := plans(t, l)
	_, err = l.t.ProposeApply(ctx, ProposeApplyInput{Env: "prod", Reason: "remove the old log bucket"})
	var denied *policy.DeniedError
	if !errors.As(err, &denied) {
		t.Errorf("prod destroy: %v", err)
	}
	if after := plans(t, l); len(after) != len(before) {
		t.Errorf("a denied proposal left a plan file: %v", after)
	}
}

func TestTamperedPlanIsNotApplied(t *testing.T) {
	l := newLab(t)
	out, err := l.t.ProposeApply(ctx, ProposeApplyInput{Env: "dev", Dir: "infra/dev", Reason: "add the new bucket"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(l.t.plansDir(), plans(t, l)[0])
	if err := os.WriteFile(path, []byte("something else"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := l.svc.Apply(ctx, out.ChangeID)
	if err == nil || !strings.Contains(err.Error(), "modified after it was reviewed") || c.Status != changes.StatusFailed {
		t.Errorf("tampered plan: %v %+v", err, c)
	}
	if len(l.tf.find("apply")) != 0 {
		t.Error("a tampered plan reached terraform apply")
	}
}

func TestStalePlanAndNoChanges(t *testing.T) {
	l := newLab(t)
	out, err := l.t.ProposeApply(ctx, ProposeApplyInput{Env: "dev", Dir: "infra/dev", Reason: "x"})
	if err != nil {
		t.Fatal(err)
	}
	l.tf.applyErr = "Error: Saved plan is stale\n\nThe given plan file can no longer be applied because the state was changed by another operation"
	if _, err := l.svc.Apply(ctx, out.ChangeID); err == nil || !strings.Contains(err.Error(), "Propose again") {
		t.Errorf("stale plan: %v", err)
	}
	if len(plans(t, l)) != 0 {
		t.Error("a failed apply must remove the plan file")
	}

	l.tf.planExit = 0
	if _, err := l.t.ProposeApply(ctx, ProposeApplyInput{Env: "dev", Dir: "infra/dev", Reason: "x"}); !isInvalid(err) || !strings.Contains(err.Error(), "no changes") {
		t.Errorf("no changes: %v", err)
	}
	if len(plans(t, l)) != 0 {
		t.Error("a plan with no changes must not be kept")
	}
	if _, err := l.t.ProposeApply(ctx, ProposeApplyInput{Env: "dev", Dir: "infra/dev", Reason: " "}); !isInvalid(err) {
		t.Errorf("empty reason: %v", err)
	}
}

func TestState(t *testing.T) {
	l := newLab(t)
	list, err := l.t.StateList(ctx, StateListInput{Env: "prod", Filter: "module.vpc"})
	if err != nil || list.Count != 2 || list.Addresses[1] != `module.vpc.aws_subnet.a["x"]` || list.Dir != "infra/prod" {
		t.Errorf("list %+v %v", list, err)
	}
	l.tf.noState = true
	empty, err := l.t.StateList(ctx, StateListInput{Env: "prod"})
	if err != nil || empty.Count != 0 || !strings.Contains(empty.Note, "No state yet") {
		t.Errorf("never applied: %+v %v", empty, err)
	}
	l.tf.noState = false
	show, err := l.t.StateShow(ctx, StateShowInput{Env: "prod", Address: "aws_instance.web"})
	if err != nil || !strings.Contains(show.Resource, `ami = "ami-123"`) {
		t.Errorf("show %+v %v", show, err)
	}
	if _, err := l.t.StateShow(ctx, StateShowInput{Env: "prod", Address: "-state=/etc/x"}); !isInvalid(err) {
		t.Errorf("flag as address: %v", err)
	}
}

func TestClassify(t *testing.T) {
	for want, actions := range map[string][]string{
		actCreate: {"create"}, actUpdate: {"update"}, actDelete: {"delete"}, actRead: {"read"},
		actReplace: {"delete", "create"}, "": {"no-op"}, actForget: {"forget"},
	} {
		if got := classify(actions); got != want {
			t.Errorf("classify(%v) = %q, want %q", actions, got, want)
		}
	}
	if classify([]string{"create", "delete"}) != actReplace {
		t.Error("create-before-destroy is a replacement")
	}
	s := Summary{Create: 2, Update: 1, Replace: 1, Delete: 1}
	if s.Line() != "2 to add, 1 to change, 1 to replace, 1 to destroy" || !s.Destructive() || s.Changes() != 5 {
		t.Errorf("%s", s.Line())
	}
	if fmt.Sprint(Summary{Create: 1}.Destructive()) != "false" {
		t.Error("creates only is not destructive")
	}
}

func TestPolicyCanDenyARootModule(t *testing.T) {
	l := newLab(t)
	pol, err := policy.Parse([]byte(`
deny_always:
  - {tool: propose_tf_apply, resource_kind: TerraformRoot, name: "infra/prod", reason: "prod infra goes through the pipeline"}
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg := l.t.tk.Config
	store, _ := changes.OpenStore(cfg.ChangesDir())
	l.t.tk.Changes = changes.NewService(cfg, pol, store)
	n := len(l.tf.calls)
	_, err = l.t.ProposeApply(ctx, ProposeApplyInput{Env: "prod", Reason: "x"})
	if err == nil || !strings.Contains(err.Error(), "goes through the pipeline") {
		t.Errorf("err = %v", err)
	}
	if len(l.tf.calls) != n {
		t.Error("a denied root module must be refused before running a plan")
	}
	if _, err := l.t.ProposeApply(ctx, ProposeApplyInput{Env: "dev", Dir: "infra/dev", Reason: "x"}); err != nil {
		t.Errorf("other roots are unaffected: %v", err)
	}
}
