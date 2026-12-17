package terraform

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

const (
	toolPlan    = "tf_plan"
	toolApply   = "propose_tf_apply"
	actionApply = "tf.apply"

	maxReasonChars = 2000
	maxTargets     = 20
	// Plan files left behind (a change that expired or was cancelled) are
	// removed after this long: they can hold secrets.
	planFileTTL = 24 * time.Hour
)

// --- running a plan

type planResult struct {
	summary Summary
	text    string // `show -no-color`, redacted and size-capped
	changed bool
	cut     bool
}

// plan writes a plan of dir to path and reads it back.
func (t *Tools) plan(ctx context.Context, env, dir, path string, targets []string, lock bool) (planResult, error) {
	args := []string{"plan", "-input=false", "-no-color", "-detailed-exitcode", "-out=" + path}
	if !lock {
		args = append(args, "-lock=false")
	}
	for _, a := range targets {
		args = append(args, "-target="+a)
	}
	res, err := t.run(ctx, env, dir, args, false, 2) // 2: the plan has changes
	if err != nil {
		return planResult{}, err
	}
	r := planResult{changed: res.ExitCode == 2}
	js, err := t.run(ctx, env, dir, []string{"show", "-json", path}, true)
	if err != nil {
		return r, err
	}
	p, err := parsePlan([]byte(js.Stdout))
	if err != nil {
		return r, err
	}
	if p.Errored {
		return r, errors.New("the plan reported errors; see `" + t.binary() + " plan` output")
	}
	r.summary = summarize(p)
	text, err := t.run(ctx, env, dir, []string{"show", "-no-color", path}, false)
	if err != nil {
		return r, err
	}
	r.text, r.cut = stripANSI(text.Stdout), text.Truncated
	return r, nil
}

func validTargets(targets []string) error {
	if len(targets) > maxTargets {
		return toolkit.Invalid("at most %d targets", maxTargets)
	}
	for _, a := range targets {
		if err := validAddress(a, "target"); err != nil {
			return err
		}
	}
	return nil
}

// --- tf_plan

type PlanInput struct {
	Env     string   `json:"env"`
	Dir     string   `json:"dir,omitempty" jsonschema:"One of the env's terraform_dirs; optional when it has only one"`
	Targets []string `json:"targets,omitempty" jsonschema:"Optional resource addresses to limit the plan to (-target); use sparingly"`
}

type PlanOutput struct {
	Env        string   `json:"env"`
	Dir        string   `json:"dir"`
	HasChanges bool     `json:"has_changes"`
	Summary    string   `json:"summary"`
	Changes    Summary  `json:"changes"`
	Warnings   []string `json:"warnings,omitempty"`
	Plan       string   `json:"plan"`
	NextStep   string   `json:"next_step"`
	Truncated  bool     `json:"truncated,omitempty"`
}

func (t *Tools) Plan(ctx context.Context, in PlanInput) (PlanOutput, error) {
	dir, err := t.root(in.Env, in.Dir)
	if err != nil {
		return PlanOutput{}, err
	}
	if err := validTargets(in.Targets); err != nil {
		return PlanOutput{}, err
	}
	if err := t.ensureInit(ctx, in.Env, dir); err != nil {
		return PlanOutput{}, err
	}
	tmp, err := os.MkdirTemp("", "devops-tfplan-")
	if err != nil {
		return PlanOutput{}, err
	}
	defer os.RemoveAll(tmp)
	// A preview doesn't take the state lock: it never writes the state, and
	// shouldn't block a person's apply.
	r, err := t.plan(ctx, in.Env, dir, filepath.Join(tmp, "preview.tfplan"), in.Targets, false)
	if err != nil {
		return PlanOutput{}, err
	}
	out := PlanOutput{
		Env: in.Env, Dir: t.dirName(in.Env, in.Dir), HasChanges: r.changed, Summary: r.summary.Line(),
		Changes: r.summary, Warnings: r.summary.warnings(), Plan: r.text, Truncated: r.cut,
		NextStep: "Nothing was changed. To make these changes, call propose_tf_apply with a reason.",
	}
	if !r.changed {
		out.Summary = "No changes: the infrastructure matches the configuration."
		out.NextStep = "Nothing to apply."
	}
	return out, nil
}

// --- propose_tf_apply

type ProposeApplyInput struct {
	Env     string   `json:"env"`
	Dir     string   `json:"dir,omitempty" jsonschema:"One of the env's terraform_dirs; optional when it has only one"`
	Targets []string `json:"targets,omitempty" jsonschema:"Optional resource addresses to limit the change to (-target); use sparingly"`
	Reason  string   `json:"reason" jsonschema:"Why this apply is needed: the evidence, the expected effect and, in prod, the blast radius and the rollback plan"`
}

type ProposalOutput struct {
	ChangeID  string   `json:"change_id"`
	Status    string   `json:"status"`
	Env       string   `json:"env"`
	Risk      string   `json:"risk"`
	Summary   string   `json:"summary"`
	Changes   Summary  `json:"changes"`
	Diff      string   `json:"diff"`
	Warnings  []string `json:"warnings,omitempty"`
	Undo      string   `json:"undo,omitempty"`
	Policy    string   `json:"policy"`
	ExpiresAt string   `json:"expires_at"`
	NextStep  string   `json:"next_step"`
	Truncated bool     `json:"truncated,omitempty"`
}

type applyParams struct {
	Dir      string   `json:"dir"`       // as configured
	PlanFile string   `json:"plan_file"` // name in the plans directory
	Targets  []string `json:"targets,omitempty"`
}

type applyPreconditions struct {
	PlanSHA256 string `json:"plan_sha256"`
	Root       string `json:"root"` // the resolved directory
	Binary     string `json:"binary"`
}

func (t *Tools) plansDir() string { return filepath.Join(t.tk.Config.ChangesDir(), "plans") }

func fileSHA256(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// cleanPlans removes plan files older than planFileTTL.
func (t *Tools) cleanPlans() {
	entries, err := os.ReadDir(t.plansDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && t.now().Sub(info.ModTime()) > planFileTTL {
			_ = os.Remove(filepath.Join(t.plansDir(), e.Name()))
		}
	}
}

func (t *Tools) ProposeApply(ctx context.Context, in ProposeApplyInput) (ProposalOutput, error) {
	svc := t.tk.Changes
	if svc == nil {
		return ProposalOutput{}, errors.New("the change workflow is not configured on this server")
	}
	dir, err := t.root(in.Env, in.Dir)
	if err != nil {
		return ProposalOutput{}, err
	}
	dirName := t.dirName(in.Env, in.Dir)
	if err := validTargets(in.Targets); err != nil {
		return ProposalOutput{}, err
	}
	switch r := strings.TrimSpace(in.Reason); {
	case r == "":
		return ProposalOutput{}, toolkit.Invalid("reason is required: say why the change is needed (in prod, include the blast radius and the rollback plan)")
	case len(r) > maxReasonChars:
		return ProposalOutput{}, toolkit.Invalid("reason is too long (%d characters, max %d)", len(r), maxReasonChars)
	}
	target := changes.Target{Kind: "TerraformRoot", Name: dirName}
	// Fail fast on a write denial, before running a plan.
	if _, err := svc.Check(toolApply, in.Env, policy.RiskWrite, target); err != nil {
		return ProposalOutput{}, err
	}
	if err := t.ensureInit(ctx, in.Env, dir); err != nil {
		return ProposalOutput{}, err
	}

	t.cleanPlans()
	if err := os.MkdirAll(t.plansDir(), 0o700); err != nil {
		return ProposalOutput{}, err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return ProposalOutput{}, err
	}
	name := "plan-" + hex.EncodeToString(rnd[:]) + ".tfplan"
	path := filepath.Join(t.plansDir(), name)
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(path)
		}
	}()
	r, err := t.plan(ctx, in.Env, dir, path, in.Targets, true)
	if err != nil {
		return ProposalOutput{}, err
	}
	if !r.changed || r.summary.Changes() == 0 {
		return ProposalOutput{}, toolkit.Invalid("the plan has no changes: the infrastructure in %s already matches the configuration", dirName)
	}
	_ = os.Chmod(path, 0o600)
	sum, err := fileSHA256(path)
	if err != nil {
		return ProposalOutput{}, err
	}

	risk := policy.RiskWrite
	if r.summary.Destructive() {
		risk = policy.RiskDestructive
	}
	warnings := r.summary.warnings()
	if len(in.Targets) > 0 {
		warnings = append(warnings, "This is a targeted plan (-target): it changes only part of the configuration, so "+
			"the rest may still differ afterwards. Terraform recommends it only for exceptional cases.")
	}
	if r.cut {
		warnings = append(warnings, "The plan text is truncated here; the counts above cover the whole plan.")
	}
	warnings = append(warnings, "Applying runs exactly this saved plan. If the state changed since (another apply, "+
		"say), Terraform refuses the stale plan and a new proposal is needed.")
	c, err := svc.Propose(changes.Proposal{
		Tool: toolApply, Action: actionApply, Env: in.Env, Context: t.binary() + ":" + dir, Target: target, Risk: risk,
		Summary: fmt.Sprintf("Terraform apply in %s (%s): %s", in.Env, dirName, r.summary.Line()),
		Reason:  in.Reason, Diff: r.text, Warnings: warnings,
		Undo: "Terraform has no automatic undo. Revert the configuration change and propose a new apply; " +
			"destroyed or replaced resources come back empty, so restore their data from backups.",
		Params:        applyParams{Dir: dirName, PlanFile: name, Targets: in.Targets},
		Preconditions: applyPreconditions{PlanSHA256: sum, Root: dir, Binary: t.binary()},
	})
	if err != nil {
		return ProposalOutput{}, err
	}
	keep = true
	d := toolkit.Details(ctx)
	d.ChangeID, d.Decision = c.ID, &c.Policy
	return ProposalOutput{
		ChangeID: c.ID, Status: string(c.Status), Env: c.Env, Risk: string(c.Risk), Summary: c.Summary,
		Changes: r.summary, Diff: c.Diff, Warnings: c.Warnings, Undo: c.Undo, Policy: c.Policy.Reason,
		ExpiresAt: c.ExpiresAt.Format(time.RFC3339), NextStep: changes.NextStep(c, c.CreatedAt), Truncated: r.cut,
	}, nil
}

// --- applying

type applier struct{ t *Tools }

func (a applier) load(c *changes.Change) (applyParams, applyPreconditions, string, error) {
	var p applyParams
	var pre applyPreconditions
	if err := errors.Join(json.Unmarshal(c.Params, &p), json.Unmarshal(c.Preconditions, &pre)); err != nil {
		return p, pre, "", fmt.Errorf("reading the change: %w", err)
	}
	if p.PlanFile != filepath.Base(p.PlanFile) || !strings.HasSuffix(p.PlanFile, ".tfplan") {
		return p, pre, "", fmt.Errorf("invalid plan file name %q", p.PlanFile)
	}
	return p, pre, filepath.Join(a.t.plansDir(), p.PlanFile), nil
}

// Verify checks that the saved plan is the one that was reviewed, for the
// same directory and binary.
func (a applier) Verify(_ context.Context, c *changes.Change) error {
	p, pre, path, err := a.load(c)
	if err != nil {
		return err
	}
	dir, err := a.t.root(c.Env, p.Dir)
	if err != nil {
		return changes.Drift("%v", err)
	}
	if dir != pre.Root || a.t.binary() != pre.Binary {
		return changes.Drift("env %s's Terraform setup changed since the proposal (%s %s, now %s %s)", c.Env, pre.Binary, pre.Root, a.t.binary(), dir)
	}
	sum, err := fileSHA256(path)
	if errors.Is(err, fs.ErrNotExist) {
		return changes.Drift("the saved plan is gone (plan files are removed after %s)", planFileTTL)
	}
	if err != nil {
		return err
	}
	if sum != pre.PlanSHA256 {
		return changes.Drift("the saved plan file was modified after it was reviewed")
	}
	return nil
}

// Apply applies the saved plan, then removes it.
func (a applier) Apply(ctx context.Context, c *changes.Change) (string, error) {
	_, pre, path, err := a.load(c)
	if err != nil {
		return "", err
	}
	defer os.Remove(path)
	res, err := a.t.run(ctx, c.Env, pre.Root, []string{"apply", "-input=false", "-no-color", path}, false)
	if err != nil {
		if strings.Contains(err.Error(), "Saved plan is stale") {
			return "", fmt.Errorf("the state changed since this plan was made, so Terraform refused it; nothing was applied. Propose again: %w", err)
		}
		return "", err
	}
	return lastLines(stripANSI(res.Stdout), 3), nil
}

// lastLines keeps the end of Terraform's output ("Apply complete! Resources: ...").
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	var keep []string
	for i := len(lines) - 1; i >= 0 && len(keep) < n; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			keep = append([]string{l}, keep...)
		}
	}
	return strings.Join(keep, "\n")
}
