package k8s

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/diff"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

// Tool names and the change actions they create.
const (
	toolScale    = "propose_k8s_scale"
	toolRestart  = "propose_k8s_rollout_restart"
	toolRollback = "propose_k8s_rollback"

	actionScale    = "k8s.scale"
	actionRestart  = "k8s.rollout_restart"
	actionRollback = "k8s.rollback"
)

const (
	revisionAnnotation    = "deployment.kubernetes.io/revision"
	changeCauseAnnotation = "kubernetes.io/change-cause"
	restartedAtAnnotation = "kubectl.kubernetes.io/restartedAt"

	maxReasonChars = 2000
)

// --- live state

// liveDeployment is the part of a Deployment the change tools read.
type liveDeployment struct {
	Metadata struct {
		Name              string            `json:"name"`
		Namespace         string            `json:"namespace"`
		UID               string            `json:"uid"`
		Generation        int64             `json:"generation"`
		Annotations       map[string]string `json:"annotations"`
		DeletionTimestamp *kubeTime         `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
		Paused   bool `json:"paused"`
		Selector struct {
			MatchLabels      map[string]string `json:"matchLabels"`
			MatchExpressions []json.RawMessage `json:"matchExpressions"`
		} `json:"selector"`
		Strategy struct {
			Type          string `json:"type"`
			RollingUpdate *struct {
				MaxSurge       any `json:"maxSurge"`
				MaxUnavailable any `json:"maxUnavailable"`
			} `json:"rollingUpdate"`
		} `json:"strategy"`
		Template json.RawMessage `json:"template"`
	} `json:"spec"`
	Status struct {
		ReadyReplicas int `json:"readyReplicas"`
	} `json:"status"`
}

func (d *liveDeployment) replicas() int {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

func (d *liveDeployment) revision() int64 {
	n, _ := strconv.ParseInt(d.Metadata.Annotations[revisionAnnotation], 10, 64)
	return n
}

func (d *liveDeployment) label() string {
	return "deployment " + d.Metadata.Namespace + "/" + d.Metadata.Name
}

// deploymentState pins what a change was proposed against.
type deploymentState struct {
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
	Replicas   int    `json:"replicas"`
	Revision   int64  `json:"revision,omitempty"`
	// For rollbacks: the ReplicaSet holding the target revision.
	TargetReplicaSet    string `json:"target_replicaset,omitempty"`
	TargetReplicaSetUID string `json:"target_replicaset_uid,omitempty"`
}

type replicaSet struct {
	Metadata struct {
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		Annotations       map[string]string `json:"annotations"`
		CreationTimestamp kubeTime          `json:"creationTimestamp"`
		OwnerReferences   []ownerRef        `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Template json.RawMessage `json:"template"`
	} `json:"spec"`
	Status struct {
		Replicas int `json:"replicas"`
	} `json:"status"`
}

type ownerRef struct {
	UID string `json:"uid"`
}

// revision is one entry of a deployment's rollout history.
type revision struct {
	number int64
	rs     replicaSet
}

// getDeployment reads a deployment, with the write context when write is set.
func (t *Tools) getDeployment(ctx context.Context, env string, write bool, ns, name string) (*liveDeployment, error) {
	var d liveDeployment
	if err := t.kc.getJSONAs(ctx, env, write, []string{"get", "deployment", name, "--namespace=" + ns}, &d); err != nil {
		if notFound(err) {
			return nil, toolkit.Invalid("deployment %q not found in namespace %q (env %s)", name, ns, env)
		}
		return nil, err
	}
	if d.Metadata.DeletionTimestamp != nil && !d.Metadata.DeletionTimestamp.IsZero() {
		return nil, toolkit.Invalid("deployment %s/%s is being deleted", ns, name)
	}
	return &d, nil
}

// history returns d's revisions, newest first: its ReplicaSets, which the
// deployment controller numbers through the revision annotation.
func (t *Tools) history(ctx context.Context, env string, write bool, d *liveDeployment) ([]revision, error) {
	args := []string{"get", "replicasets", "--namespace=" + d.Metadata.Namespace}
	if sel := matchLabelsSelector(d); sel != "" {
		args = append(args, "--selector="+sel)
	}
	var list struct{ Items []replicaSet }
	if err := t.kc.getJSONAs(ctx, env, write, args, &list); err != nil {
		return nil, err
	}
	var revs []revision
	for _, rs := range list.Items {
		if !slices.Contains(rs.Metadata.OwnerReferences, ownerRef{UID: d.Metadata.UID}) {
			continue
		}
		n, err := strconv.ParseInt(rs.Metadata.Annotations[revisionAnnotation], 10, 64)
		if err != nil || n <= 0 {
			continue
		}
		revs = append(revs, revision{number: n, rs: rs})
	}
	slices.SortFunc(revs, func(a, b revision) int { return cmp.Compare(b.number, a.number) })
	return revs, nil
}

// matchLabelsSelector turns a selector made only of matchLabels into a label
// selector string; with matchExpressions it returns "" (list them all).
func matchLabelsSelector(d *liveDeployment) string {
	if len(d.Spec.Selector.MatchExpressions) > 0 || len(d.Spec.Selector.MatchLabels) == 0 {
		return ""
	}
	parts := make([]string, 0, len(d.Spec.Selector.MatchLabels))
	for k, v := range d.Spec.Selector.MatchLabels {
		parts = append(parts, k+"="+v)
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// podTemplate is the part of a pod template the summaries read.
type podTemplate struct {
	Spec struct {
		InitContainers []struct{ Name, Image string } `json:"initContainers"`
		Containers     []struct{ Name, Image string } `json:"containers"`
	} `json:"spec"`
}

// templateImages lists "container=image" for every container of a template.
func templateImages(raw json.RawMessage) []string {
	var t podTemplate
	_ = json.Unmarshal(raw, &t)
	var out []string
	for _, c := range t.Spec.InitContainers {
		out = append(out, c.Name+"="+c.Image+" (init)")
	}
	for _, c := range t.Spec.Containers {
		out = append(out, c.Name+"="+c.Image)
	}
	return out
}

// renderTemplate renders a pod template as YAML for diffing, without the
// fields the controller adds to every ReplicaSet.
func renderTemplate(raw json.RawMessage) (string, error) {
	var tmpl map[string]any
	if err := json.Unmarshal(raw, &tmpl); err != nil {
		return "", fmt.Errorf("parsing pod template: %w", err)
	}
	if md, ok := tmpl["metadata"].(map[string]any); ok {
		if labels, ok := md["labels"].(map[string]any); ok {
			delete(labels, "pod-template-hash")
			if len(labels) == 0 {
				delete(md, "labels")
			}
		}
		delete(md, "creationTimestamp")
		if len(md) == 0 {
			delete(tmpl, "metadata")
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(tmpl); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// hpaWarning returns a warning if a HorizontalPodAutoscaler manages d.
func (t *Tools) hpaWarning(ctx context.Context, env string, d *liveDeployment) string {
	var list struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
			Spec     struct {
				ScaleTargetRef struct{ Kind, Name string } `json:"scaleTargetRef"`
				MinReplicas    *int                        `json:"minReplicas"`
				MaxReplicas    int                         `json:"maxReplicas"`
			} `json:"spec"`
		}
	}
	err := t.kc.getJSONAs(ctx, env, true, []string{"get", "horizontalpodautoscalers", "--namespace=" + d.Metadata.Namespace}, &list)
	if err != nil {
		return "Could not check for a HorizontalPodAutoscaler on this deployment; if one exists it will override a manual scale."
	}
	for _, h := range list.Items {
		if h.Spec.ScaleTargetRef.Kind == "Deployment" && h.Spec.ScaleTargetRef.Name == d.Metadata.Name {
			minReplicas := 1
			if h.Spec.MinReplicas != nil {
				minReplicas = *h.Spec.MinReplicas
			}
			return fmt.Sprintf("HorizontalPodAutoscaler %s manages this deployment's replicas (min %d, max %d) and will undo a manual scale within seconds; change the autoscaler instead (scaling to 0 does pause it).",
				h.Metadata.Name, minReplicas, h.Spec.MaxReplicas)
		}
	}
	return ""
}

// --- inputs and output

type ProposeScaleInput struct {
	Env        string `json:"env"`
	Namespace  string `json:"namespace" jsonschema:"Kubernetes namespace"`
	Deployment string `json:"deployment" jsonschema:"Deployment name"`
	Replicas   int    `json:"replicas" jsonschema:"Desired number of replicas; 0 stops every pod and counts as destructive"`
	Reason     string `json:"reason" jsonschema:"Why: the evidence, the expected effect and, in prod, the blast radius and rollback plan. The approver reads this."`
}

type ProposeRestartInput struct {
	Env        string `json:"env"`
	Namespace  string `json:"namespace" jsonschema:"Kubernetes namespace"`
	Deployment string `json:"deployment" jsonschema:"Deployment name"`
	Reason     string `json:"reason" jsonschema:"Why: the evidence, the expected effect and, in prod, the blast radius and rollback plan. The approver reads this."`
}

type ProposeRollbackInput struct {
	Env        string `json:"env"`
	Namespace  string `json:"namespace" jsonschema:"Kubernetes namespace"`
	Deployment string `json:"deployment" jsonschema:"Deployment name"`
	ToRevision int64  `json:"to_revision,omitempty" jsonschema:"Revision to roll back to, from k8s_rollout_history. Default: the revision before the live one."`
	Reason     string `json:"reason" jsonschema:"Why: the evidence, the expected effect and, in prod, the blast radius and rollback plan. The approver reads this."`
}

// ProposalOutput is what every propose_* tool returns.
type ProposalOutput struct {
	ChangeID  string   `json:"change_id"`
	Status    string   `json:"status"`
	Env       string   `json:"env"`
	Risk      string   `json:"risk"`
	Summary   string   `json:"summary"`
	Diff      string   `json:"diff"`
	Warnings  []string `json:"warnings,omitempty"`
	Undo      string   `json:"undo,omitempty"`
	Policy    string   `json:"policy"`
	ExpiresAt string   `json:"expires_at"`
	NextStep  string   `json:"next_step"`
	Truncated bool     `json:"truncated,omitempty"`
}

type scaleParams struct {
	Replicas int `json:"replicas"`
}

type rollbackParams struct {
	ToRevision int64 `json:"to_revision"`
}

func validReason(reason string) error {
	switch r := strings.TrimSpace(reason); {
	case r == "":
		return toolkit.Invalid("reason is required: say why the change is needed (in prod, include the blast radius and the rollback plan)")
	case len(r) > maxReasonChars:
		return toolkit.Invalid("reason is too long (%d characters, max %d)", len(r), maxReasonChars)
	}
	return nil
}

func validTarget(ns, name string) error {
	if err := validLabel(ns, "namespace"); err != nil {
		return err
	}
	return validName(name, "deployment")
}

func (t *Tools) changesService() (*changes.Service, error) {
	if t.kc.tk.Changes == nil {
		return nil, fmt.Errorf("the change workflow is not configured on this server")
	}
	return t.kc.tk.Changes, nil
}

// propose runs the dry run, records the change and builds the tool output.
func (t *Tools) propose(ctx context.Context, p changes.Proposal, dryRun []string) (ProposalOutput, error) {
	svc, err := t.changesService()
	if err != nil {
		return ProposalOutput{}, err
	}
	if _, err := t.kc.runWrite(ctx, p.Env, append(dryRun, "--dry-run=server"), false); err != nil {
		return ProposalOutput{}, fmt.Errorf("the API server rejected this change in a server-side dry run, so nothing was recorded: %w", err)
	}
	c, err := svc.Propose(p)
	if err != nil {
		return ProposalOutput{}, err
	}
	d := toolkit.Details(ctx)
	d.ChangeID, d.Decision = c.ID, &c.Policy
	return ProposalOutput{
		ChangeID:  c.ID,
		Status:    string(c.Status),
		Env:       c.Env,
		Risk:      string(c.Risk),
		Summary:   c.Summary,
		Diff:      c.Diff,
		Warnings:  c.Warnings,
		Undo:      c.Undo,
		Policy:    c.Policy.Reason,
		ExpiresAt: c.ExpiresAt.Format(time.RFC3339),
		NextStep:  changes.NextStep(c, c.CreatedAt),
	}, nil
}

// precheck refuses early, before touching the cluster, when the policy
// denies the call outright.
func (t *Tools) precheck(tool, env string, risk policy.Risk, target changes.Target) (string, error) {
	svc, err := t.changesService()
	if err != nil {
		return "", err
	}
	if _, err := svc.Check(tool, env, risk, target); err != nil {
		return "", err
	}
	return t.kc.writeContext(env)
}

// --- propose_k8s_scale

func (t *Tools) ProposeScale(ctx context.Context, in ProposeScaleInput) (ProposalOutput, error) {
	if err := validTarget(in.Namespace, in.Deployment); err != nil {
		return ProposalOutput{}, err
	}
	if err := validReason(in.Reason); err != nil {
		return ProposalOutput{}, err
	}
	maxReplicas := t.kc.tk.Config.Limits.MaxReplicas
	if in.Replicas < 0 || in.Replicas > maxReplicas {
		return ProposalOutput{}, toolkit.Invalid("replicas must be between 0 and %d (limits.max_replicas)", maxReplicas)
	}
	risk := policy.RiskWrite
	if in.Replicas == 0 {
		risk = policy.RiskDestructive
	}
	target := changes.Target{Kind: "Deployment", Namespace: in.Namespace, Name: in.Deployment}
	kctx, err := t.precheck(toolScale, in.Env, risk, target)
	if err != nil {
		return ProposalOutput{}, err
	}
	d, err := t.getDeployment(ctx, in.Env, true, in.Namespace, in.Deployment)
	if err != nil {
		return ProposalOutput{}, err
	}
	current := d.replicas()
	if current == in.Replicas {
		return ProposalOutput{}, toolkit.Invalid("%s already has %d replicas; nothing to change", d.label(), current)
	}
	var warnings []string
	if in.Replicas == 0 {
		warnings = append(warnings, "Scaling to 0 stops every pod of this deployment: whatever it serves is down until it is scaled up again.")
	}
	if w := t.hpaWarning(ctx, in.Env, d); w != "" {
		warnings = append(warnings, w)
	}
	if d.Status.ReadyReplicas < current {
		warnings = append(warnings, fmt.Sprintf("Only %d of %d replicas are ready right now; more replicas won't help if the pods themselves are failing.", d.Status.ReadyReplicas, current))
	}
	return t.propose(ctx, changes.Proposal{
		Tool: toolScale, Action: actionScale, Env: in.Env, Context: kctx, Target: target, Risk: risk,
		Summary: fmt.Sprintf("Scale %s in %s from %d to %d replicas", d.label(), in.Env, current, in.Replicas),
		Reason:  in.Reason,
		Diff: diff.Unified(d.label()+" (live)", d.label()+" (proposed)",
			fmt.Sprintf("spec:\n  replicas: %d\n", current), fmt.Sprintf("spec:\n  replicas: %d\n", in.Replicas), 3),
		Warnings:      warnings,
		Undo:          fmt.Sprintf("propose_k8s_scale env=%s namespace=%s deployment=%s replicas=%d", in.Env, in.Namespace, in.Deployment, current),
		Params:        scaleParams{Replicas: in.Replicas},
		Preconditions: deploymentState{UID: d.Metadata.UID, Generation: d.Metadata.Generation, Replicas: current},
	}, []string{"scale", "deployment/" + in.Deployment, "--namespace=" + in.Namespace, "--replicas=" + strconv.Itoa(in.Replicas)})
}

// --- propose_k8s_rollout_restart

func strategySummary(d *liveDeployment) string {
	if d.Spec.Strategy.Type == "Recreate" {
		return "all at once (Recreate strategy)"
	}
	surge, unavailable := "25%", "25%"
	if ru := d.Spec.Strategy.RollingUpdate; ru != nil {
		surge, unavailable = intOrString(ru.MaxSurge, surge), intOrString(ru.MaxUnavailable, unavailable)
	}
	return fmt.Sprintf("a few at a time (rolling update: max surge %s, max unavailable %s)", surge, unavailable)
}

func intOrString(v any, def string) string {
	switch x := v.(type) {
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	}
	return def
}

func (t *Tools) ProposeRestart(ctx context.Context, in ProposeRestartInput) (ProposalOutput, error) {
	if err := validTarget(in.Namespace, in.Deployment); err != nil {
		return ProposalOutput{}, err
	}
	if err := validReason(in.Reason); err != nil {
		return ProposalOutput{}, err
	}
	target := changes.Target{Kind: "Deployment", Namespace: in.Namespace, Name: in.Deployment}
	kctx, err := t.precheck(toolRestart, in.Env, policy.RiskWrite, target)
	if err != nil {
		return ProposalOutput{}, err
	}
	d, err := t.getDeployment(ctx, in.Env, true, in.Namespace, in.Deployment)
	if err != nil {
		return ProposalOutput{}, err
	}
	if d.Spec.Paused {
		return ProposalOutput{}, toolkit.Invalid("rollouts of %s are paused, so a restart would not take effect; a human has to resume it first", d.label())
	}
	var warnings []string
	if d.Spec.Strategy.Type == "Recreate" {
		warnings = append(warnings, "This deployment uses the Recreate strategy: every pod stops before the new ones start, so it is down during the restart.")
	}
	if d.replicas() == 0 {
		warnings = append(warnings, "The deployment has 0 replicas, so a restart replaces nothing until it is scaled up.")
	} else if d.Status.ReadyReplicas < d.replicas() {
		warnings = append(warnings, fmt.Sprintf("Only %d of %d replicas are ready. A restart replaces pods with identical ones: it does not fix crash loops, bad images or bad config.", d.Status.ReadyReplicas, d.replicas()))
	}

	var tmpl struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(d.Spec.Template, &tmpl)
	before := "spec:\n  template:\n    metadata:\n      annotations:\n"
	after := before
	if prev, ok := tmpl.Metadata.Annotations[restartedAtAnnotation]; ok {
		before += fmt.Sprintf("        %s: %q\n", restartedAtAnnotation, prev)
	}
	after += fmt.Sprintf("        %s: <time of apply>\n", restartedAtAnnotation)

	return t.propose(ctx, changes.Proposal{
		Tool: toolRestart, Action: actionRestart, Env: in.Env, Context: kctx, Target: target, Risk: policy.RiskWrite,
		Summary:       fmt.Sprintf("Restart the %d pod(s) of %s in %s, %s", d.replicas(), d.label(), in.Env, strategySummary(d)),
		Reason:        in.Reason,
		Diff:          diff.Unified(d.label()+" (live)", d.label()+" (proposed)", before, after, 3),
		Warnings:      warnings,
		Undo:          "Not needed: a restart only replaces pods with identical ones; nothing in the spec changes except the restartedAt annotation.",
		Preconditions: deploymentState{UID: d.Metadata.UID, Generation: d.Metadata.Generation, Replicas: d.replicas()},
	}, restartDryRun(in.Namespace, in.Deployment, time.Now()))
}

// restartDryRun is the dry run for a restart. `kubectl rollout restart` has
// no --dry-run flag, so the dry run sends the patch it makes: a new
// restartedAt annotation on the pod template.
func restartDryRun(namespace, name string, now time.Time) []string {
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{restartedAtAnnotation: now.UTC().Format(time.RFC3339)},
	}}}})
	return []string{"patch", "deployment/" + name, "--namespace=" + namespace, "--type=strategic", "--patch=" + string(patch)}
}

// --- propose_k8s_rollback

func (t *Tools) ProposeRollback(ctx context.Context, in ProposeRollbackInput) (ProposalOutput, error) {
	if err := validTarget(in.Namespace, in.Deployment); err != nil {
		return ProposalOutput{}, err
	}
	if err := validReason(in.Reason); err != nil {
		return ProposalOutput{}, err
	}
	if in.ToRevision < 0 {
		return ProposalOutput{}, toolkit.Invalid("to_revision must be positive")
	}
	target := changes.Target{Kind: "Deployment", Namespace: in.Namespace, Name: in.Deployment}
	kctx, err := t.precheck(toolRollback, in.Env, policy.RiskWrite, target)
	if err != nil {
		return ProposalOutput{}, err
	}
	d, err := t.getDeployment(ctx, in.Env, true, in.Namespace, in.Deployment)
	if err != nil {
		return ProposalOutput{}, err
	}
	if d.Spec.Paused {
		return ProposalOutput{}, toolkit.Invalid("rollouts of %s are paused, so a rollback would not take effect; a human has to resume it first", d.label())
	}
	revs, err := t.history(ctx, in.Env, true, d)
	if err != nil {
		return ProposalOutput{}, err
	}
	live := d.revision()
	if live == 0 || !slices.ContainsFunc(revs, func(r revision) bool { return r.number == live }) {
		return ProposalOutput{}, fmt.Errorf("could not find the live revision of %s; check k8s_rollout_history", d.label())
	}
	var to revision
	switch {
	case in.ToRevision == 0:
		i := slices.IndexFunc(revs, func(r revision) bool { return r.number < live })
		if i < 0 {
			return ProposalOutput{}, toolkit.Invalid("%s has no revision before the live one (%d) to roll back to", d.label(), live)
		}
		to = revs[i]
	case in.ToRevision == live:
		return ProposalOutput{}, toolkit.Invalid("revision %d is already live", live)
	default:
		i := slices.IndexFunc(revs, func(r revision) bool { return r.number == in.ToRevision })
		if i < 0 {
			var have []string
			for _, r := range revs {
				have = append(have, strconv.FormatInt(r.number, 10))
			}
			return ProposalOutput{}, toolkit.Invalid("revision %d not found; %s has revisions %s (live: %d)", in.ToRevision, d.label(), strings.Join(have, ", "), live)
		}
		to = revs[i]
	}

	liveYAML, err := renderTemplate(d.Spec.Template)
	if err != nil {
		return ProposalOutput{}, err
	}
	toYAML, err := renderTemplate(to.rs.Spec.Template)
	if err != nil {
		return ProposalOutput{}, err
	}
	if liveYAML == toYAML {
		return ProposalOutput{}, toolkit.Invalid("revision %d has the same pod template as the live revision %d; rolling back would change nothing", to.number, live)
	}

	summary := fmt.Sprintf("Roll back %s in %s from revision %d to revision %d", d.label(), in.Env, live, to.number)
	if from, toImgs := templateImages(d.Spec.Template), templateImages(to.rs.Spec.Template); !slices.Equal(from, toImgs) {
		summary += fmt.Sprintf(" (images %s → %s)", strings.Join(from, ", "), strings.Join(toImgs, ", "))
	}
	var warnings []string
	var skipped []string
	for _, r := range revs {
		if r.number < live && r.number > to.number {
			skipped = append(skipped, strconv.FormatInt(r.number, 10))
		}
	}
	if len(skipped) > 0 {
		warnings = append(warnings, fmt.Sprintf("This goes back more than one step: it skips revision(s) %s.", strings.Join(skipped, ", ")))
	}
	if cause := to.rs.Metadata.Annotations[changeCauseAnnotation]; cause != "" {
		warnings = append(warnings, fmt.Sprintf("Revision %d was recorded with change-cause %q.", to.number, cause))
	}

	label := d.label()
	return t.propose(ctx, changes.Proposal{
		Tool: toolRollback, Action: actionRollback, Env: in.Env, Context: kctx, Target: target, Risk: policy.RiskWrite,
		Summary:  summary,
		Reason:   in.Reason,
		Diff:     diff.Unified(fmt.Sprintf("%s pod template (live, revision %d)", label, live), fmt.Sprintf("%s pod template (revision %d)", label, to.number), liveYAML, toYAML, 3),
		Warnings: warnings,
		Undo:     fmt.Sprintf("propose_k8s_rollback env=%s namespace=%s deployment=%s to_revision=%d (revision %d stays in the history after the rollback)", in.Env, in.Namespace, in.Deployment, live, live),
		Params:   rollbackParams{ToRevision: to.number},
		Preconditions: deploymentState{
			UID: d.Metadata.UID, Generation: d.Metadata.Generation, Replicas: d.replicas(), Revision: live,
			TargetReplicaSet: to.rs.Metadata.Name, TargetReplicaSetUID: to.rs.Metadata.UID,
		},
	}, []string{"rollout", "undo", "deployment/" + in.Deployment, "--namespace=" + in.Namespace, "--to-revision=" + strconv.FormatInt(to.number, 10)})
}

// --- k8s_rollout_history

type RolloutHistoryInput struct {
	Env        string `json:"env"`
	Namespace  string `json:"namespace" jsonschema:"Kubernetes namespace"`
	Deployment string `json:"deployment" jsonschema:"Deployment name"`
}

// RevisionSummary is one revision of a deployment.
type RevisionSummary struct {
	Revision    int64    `json:"revision"`
	Live        bool     `json:"live,omitempty"`
	Images      []string `json:"images"`
	Pods        int      `json:"pods"`
	Created     string   `json:"created,omitempty"`
	Age         string   `json:"age,omitempty"`
	ChangeCause string   `json:"change_cause,omitempty"`
}

type RolloutHistoryOutput struct {
	Env          string            `json:"env"`
	Namespace    string            `json:"namespace"`
	Deployment   string            `json:"deployment"`
	LiveRevision int64             `json:"live_revision"`
	Revisions    []RevisionSummary `json:"revisions"`
	Truncated    bool              `json:"truncated,omitempty"`
}

func (t *Tools) RolloutHistory(ctx context.Context, in RolloutHistoryInput) (RolloutHistoryOutput, error) {
	if err := validTarget(in.Namespace, in.Deployment); err != nil {
		return RolloutHistoryOutput{}, err
	}
	d, err := t.getDeployment(ctx, in.Env, false, in.Namespace, in.Deployment)
	if err != nil {
		return RolloutHistoryOutput{}, err
	}
	revs, err := t.history(ctx, in.Env, false, d)
	if err != nil {
		return RolloutHistoryOutput{}, err
	}
	now := t.now()
	out := RolloutHistoryOutput{Env: in.Env, Namespace: in.Namespace, Deployment: in.Deployment, LiveRevision: d.revision(), Revisions: []RevisionSummary{}}
	for _, r := range revs {
		out.Revisions = append(out.Revisions, RevisionSummary{
			Revision:    r.number,
			Live:        r.number == d.revision(),
			Images:      templateImages(r.rs.Spec.Template),
			Pods:        r.rs.Status.Replicas,
			Created:     stamp(r.rs.Metadata.CreationTimestamp),
			Age:         age(r.rs.Metadata.CreationTimestamp, now),
			ChangeCause: r.rs.Metadata.Annotations[changeCauseAnnotation],
		})
	}
	return out, nil
}

// --- appliers: re-check the live state, then apply

type applier struct {
	t      *Tools
	action string
}

func (a applier) Verify(ctx context.Context, c *changes.Change) error {
	kctx, err := a.t.kc.writeContext(c.Env)
	if err != nil {
		return err
	}
	if kctx != c.Context {
		return changes.Drift("env %s now uses kubectl context %q, but the change was proposed against %q", c.Env, kctx, c.Context)
	}
	var pre deploymentState
	if err := json.Unmarshal(c.Preconditions, &pre); err != nil {
		return fmt.Errorf("reading the change's preconditions: %w", err)
	}
	var d liveDeployment
	err = a.t.kc.getJSONAs(ctx, c.Env, true, []string{"get", "deployment", c.Target.Name, "--namespace=" + c.Target.Namespace}, &d)
	switch {
	case notFound(err):
		return changes.Drift("deployment %s/%s no longer exists", c.Target.Namespace, c.Target.Name)
	case err != nil:
		return err
	case d.Metadata.UID != pre.UID:
		return changes.Drift("deployment %s/%s was deleted and re-created", c.Target.Namespace, c.Target.Name)
	case d.Metadata.Generation != pre.Generation:
		return changes.Drift("the deployment's spec was changed by someone else (generation %d, now %d)", pre.Generation, d.Metadata.Generation)
	case d.Metadata.DeletionTimestamp != nil && !d.Metadata.DeletionTimestamp.IsZero():
		return changes.Drift("deployment %s/%s is being deleted", c.Target.Namespace, c.Target.Name)
	}
	if a.action != actionRollback {
		return nil
	}
	if d.revision() != pre.Revision {
		return changes.Drift("the live revision is now %d (was %d)", d.revision(), pre.Revision)
	}
	var params rollbackParams
	if err := json.Unmarshal(c.Params, &params); err != nil {
		return fmt.Errorf("reading the change's params: %w", err)
	}
	var rs replicaSet
	err = a.t.kc.getJSONAs(ctx, c.Env, true, []string{"get", "replicaset", pre.TargetReplicaSet, "--namespace=" + c.Target.Namespace}, &rs)
	switch {
	case notFound(err):
		return changes.Drift("revision %d (ReplicaSet %s) no longer exists", params.ToRevision, pre.TargetReplicaSet)
	case err != nil:
		return err
	case rs.Metadata.UID != pre.TargetReplicaSetUID || rs.Metadata.Annotations[revisionAnnotation] != strconv.FormatInt(params.ToRevision, 10):
		return changes.Drift("ReplicaSet %s no longer holds revision %d", pre.TargetReplicaSet, params.ToRevision)
	}
	return nil
}

func (a applier) Apply(ctx context.Context, c *changes.Change) (string, error) {
	ns, name := "--namespace="+c.Target.Namespace, "deployment/"+c.Target.Name
	var args []string
	switch a.action {
	case actionScale:
		var p scaleParams
		var pre deploymentState
		if err := errors.Join(json.Unmarshal(c.Params, &p), json.Unmarshal(c.Preconditions, &pre)); err != nil {
			return "", err
		}
		// --current-replicas makes the API refuse if someone scaled it meanwhile.
		args = []string{"scale", name, ns, "--replicas=" + strconv.Itoa(p.Replicas), "--current-replicas=" + strconv.Itoa(pre.Replicas)}
	case actionRestart:
		args = []string{"rollout", "restart", name, ns}
	case actionRollback:
		var p rollbackParams
		if err := json.Unmarshal(c.Params, &p); err != nil {
			return "", err
		}
		args = []string{"rollout", "undo", name, ns, "--to-revision=" + strconv.FormatInt(p.ToRevision, 10)}
	default:
		return "", fmt.Errorf("unknown action %q", a.action)
	}
	res, err := a.t.kc.runWrite(ctx, c.Env, args, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Stdout), nil
}
