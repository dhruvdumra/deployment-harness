// Package changetools exposes the change workflow and the audit log as MCP
// tools: list_pending_changes, get_change, apply_change, cancel_change and
// get_audit_log.
//
// None of these take an env, so they are not checked against an
// environment's policy directly: apply_change enforces the policy of the
// change it applies, through the change service.
package changetools

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

// --- inputs and outputs

type ListInput struct {
	Env           string `json:"env,omitempty"`
	IncludeClosed bool   `json:"include_closed,omitempty" jsonschema:"Also list applied, failed, rejected, cancelled and expired changes"`
	Limit         int    `json:"limit,omitempty" jsonschema:"Maximum number of changes, newest first (default 20, max 100)"`
}

// ChangeRow is one line of list_pending_changes.
type ChangeRow struct {
	ChangeID   string `json:"change_id"`
	Status     string `json:"status"`
	Env        string `json:"env"`
	Risk       string `json:"risk"`
	Summary    string `json:"summary"`
	CreatedAt  string `json:"created_at"`
	ExpiresAt  string `json:"expires_at"`
	ApprovedBy string `json:"approved_by,omitempty"`
}

type ListOutput struct {
	Count     int         `json:"count"`
	Changes   []ChangeRow `json:"changes"`
	Truncated bool        `json:"truncated,omitempty"`
}

type IDInput struct {
	ChangeID string `json:"change_id" jsonschema:"The change_id a propose_* tool returned, e.g. chg_k7d2mq4x"`
}

type CancelInput struct {
	ChangeID string `json:"change_id" jsonschema:"The change_id a propose_* tool returned, e.g. chg_k7d2mq4x"`
	Reason   string `json:"reason,omitempty" jsonschema:"Why the change is withdrawn"`
}

// Review is an approval, rejection or cancellation.
type Review struct {
	By   string `json:"by"`
	At   string `json:"at"`
	Note string `json:"note,omitempty"`
	Auto bool   `json:"auto,omitempty"`
}

// ChangeOutput is one change in full.
type ChangeOutput struct {
	ChangeID     string   `json:"change_id"`
	Status       string   `json:"status"`
	Tool         string   `json:"tool"`
	Env          string   `json:"env"`
	Target       string   `json:"target"`
	Risk         string   `json:"risk"`
	Summary      string   `json:"summary"`
	Reason       string   `json:"reason"`
	Diff         string   `json:"diff,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
	Undo         string   `json:"undo,omitempty"`
	Policy       string   `json:"policy"`
	CreatedAt    string   `json:"created_at"`
	ExpiresAt    string   `json:"expires_at"`
	Approval     *Review  `json:"approval,omitempty"`
	Rejection    *Review  `json:"rejection,omitempty"`
	Cancellation *Review  `json:"cancellation,omitempty"`
	AppliedAt    string   `json:"applied_at,omitempty"`
	Result       string   `json:"result,omitempty"`
	Error        string   `json:"error,omitempty"`
	NextStep     string   `json:"next_step"`
	Truncated    bool     `json:"truncated,omitempty"`
}

type AuditInput struct {
	Since    string `json:"since,omitempty" jsonschema:"Only entries newer than this: a duration such as 30m, 24h or 7d, or an RFC 3339 time"`
	Env      string `json:"env,omitempty"`
	Tool     string `json:"tool,omitempty" jsonschema:"Only this tool; * is a wildcard, e.g. propose_*"`
	Status   string `json:"status,omitempty" jsonschema:"Only entries with this status"`
	ChangeID string `json:"change_id,omitempty" jsonschema:"Only entries about this change: its proposal, approval and apply"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Maximum entries, newest first (default 50, max 200)"`
}

// AuditRow is one audit log entry.
type AuditRow struct {
	TS         string `json:"ts"`
	Tool       string `json:"tool"`
	Env        string `json:"env,omitempty"`
	Status     string `json:"status"`
	ChangeID   string `json:"change_id,omitempty"`
	Risk       string `json:"risk,omitempty"`
	Decision   string `json:"decision,omitempty"`
	Approver   string `json:"approver,omitempty"`
	Error      string `json:"error,omitempty"`
	Args       any    `json:"args,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

type AuditOutput struct {
	Count           int        `json:"count"`
	Entries         []AuditRow `json:"entries"`
	UnreadableLines int        `json:"unreadable_lines,omitempty"`
	Truncated       bool       `json:"truncated,omitempty"`
}

// --- implementations

type tools struct {
	tk  *toolkit.Toolkit
	svc *changes.Service
	now func() time.Time
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func review(r *changes.Review) *Review {
	if r == nil {
		return nil
	}
	return &Review{By: r.By, At: stamp(r.At), Note: r.Note, Auto: r.Auto}
}

func toOutput(c *changes.Change, now time.Time) ChangeOutput {
	out := ChangeOutput{
		ChangeID: c.ID, Status: string(c.EffectiveStatus(now)), Tool: c.Tool, Env: c.Env,
		Target: c.Target.String(), Risk: string(c.Risk), Summary: c.Summary, Reason: c.Reason,
		Diff: c.Diff, Warnings: c.Warnings, Undo: c.Undo, Policy: c.Policy.Reason,
		CreatedAt: stamp(c.CreatedAt), ExpiresAt: stamp(c.ExpiresAt),
		Approval: review(c.Approval), Rejection: review(c.Rejection), Cancellation: review(c.Cancellation),
		Result: c.Result, Error: c.Error, NextStep: changes.NextStep(c, now),
	}
	if c.AppliedAt != nil {
		out.AppliedAt = stamp(*c.AppliedAt)
	}
	return out
}

func validID(id string) error {
	if !changes.ValidID(id) {
		return toolkit.Invalid("invalid change_id %q: change IDs look like chg_k7d2mq4x", id)
	}
	return nil
}

// note records the change's details in the call's audit entry.
func note(ctx context.Context, c *changes.Change) {
	if c == nil {
		return
	}
	d := toolkit.Details(ctx)
	d.Env, d.ChangeID, d.Approver = c.Env, c.ID, c.ApprovedBy()
	d.Decision = &policy.Decision{Effect: c.Policy.Effect, Risk: c.Risk, Reason: c.Policy.Reason}
}

func (t *tools) List(_ context.Context, in ListInput) (ListOutput, error) {
	limit := in.Limit
	switch {
	case limit <= 0:
		limit = 20
	case limit > 100:
		limit = 100
	}
	f := changes.Filter{Env: in.Env, Limit: limit}
	if !in.IncludeClosed {
		f.Statuses = []changes.Status{changes.StatusPending, changes.StatusApproved}
	}
	list, err := t.svc.List(f)
	if err != nil {
		return ListOutput{}, err
	}
	now := t.now()
	out := ListOutput{Count: len(list), Changes: make([]ChangeRow, 0, len(list))}
	for _, c := range list {
		out.Changes = append(out.Changes, ChangeRow{
			ChangeID: c.ID, Status: string(c.EffectiveStatus(now)), Env: c.Env, Risk: string(c.Risk),
			Summary: c.Summary, CreatedAt: stamp(c.CreatedAt), ExpiresAt: stamp(c.ExpiresAt), ApprovedBy: c.ApprovedBy(),
		})
	}
	return out, nil
}

func (t *tools) Get(ctx context.Context, in IDInput) (ChangeOutput, error) {
	if err := validID(in.ChangeID); err != nil {
		return ChangeOutput{}, err
	}
	toolkit.Details(ctx).ChangeID = in.ChangeID
	c, err := t.svc.Get(in.ChangeID)
	if err != nil {
		return ChangeOutput{}, err
	}
	toolkit.Details(ctx).Env = c.Env
	return toOutput(c, t.now()), nil
}

func (t *tools) Apply(ctx context.Context, in IDInput) (ChangeOutput, error) {
	if err := validID(in.ChangeID); err != nil {
		return ChangeOutput{}, err
	}
	toolkit.Details(ctx).ChangeID = in.ChangeID
	c, err := t.svc.Apply(ctx, in.ChangeID)
	note(ctx, c)
	if err != nil {
		return ChangeOutput{}, err
	}
	return toOutput(c, t.now()), nil
}

func (t *tools) Cancel(ctx context.Context, in CancelInput) (ChangeOutput, error) {
	if err := validID(in.ChangeID); err != nil {
		return ChangeOutput{}, err
	}
	toolkit.Details(ctx).ChangeID = in.ChangeID
	c, err := t.svc.Cancel(in.ChangeID, "agent", strings.TrimSpace(in.Reason))
	note(ctx, c)
	if err != nil {
		return ChangeOutput{}, err
	}
	return toOutput(c, t.now()), nil
}

var daysRE = regexp.MustCompile(`^([1-9][0-9]{0,3})d$`)

// parseSince accepts a Go duration (30m, 24h), a number of days (7d) or an
// RFC 3339 time.
func parseSince(s string, now time.Time) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if m := daysRE.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		return now.AddDate(0, 0, -n), nil
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return now.Add(-d), nil
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts, nil
	}
	return time.Time{}, toolkit.Invalid("invalid since %q: use a duration like 30m, 24h or 7d, or an RFC 3339 time", s)
}

func (t *tools) Audit(_ context.Context, in AuditInput) (AuditOutput, error) {
	since, err := parseSince(in.Since, t.now())
	if err != nil {
		return AuditOutput{}, err
	}
	if in.ChangeID != "" {
		if err := validID(in.ChangeID); err != nil {
			return AuditOutput{}, err
		}
	}
	limit := in.Limit
	switch {
	case limit <= 0:
		limit = 50
	case limit > 200:
		limit = 200
	}
	entries, unreadable, err := audit.Read(t.tk.Audit.Path(), audit.Query{
		Since: since, Env: in.Env, Tool: in.Tool, Status: in.Status, ChangeID: in.ChangeID, Limit: limit,
	})
	if err != nil {
		return AuditOutput{}, err
	}
	out := AuditOutput{Count: len(entries), Entries: make([]AuditRow, 0, len(entries)), UnreadableLines: unreadable}
	for _, e := range entries {
		row := AuditRow{
			TS: e.TS, Tool: e.Tool, Env: e.Env, Status: e.Status, ChangeID: e.ChangeID, Risk: e.Risk,
			Decision: e.Decision, Error: e.Error, Args: e.Args, DurationMS: e.DurationMS,
		}
		if e.Approver != nil {
			row.Approver = *e.Approver
		}
		out.Entries = append(out.Entries, row)
	}
	return out, nil
}

// --- registration

// Register adds the change and audit tools. It needs tk.Changes.
func Register(tk *toolkit.Toolkit) {
	t := &tools{tk: tk, svc: tk.Changes, now: time.Now}
	optionalEnv := func(p map[string]*jsonschema.Schema) {
		p["env"].Description = "Only this environment (" + strings.Join(tk.Config.EnvNames(), ", ") + ")"
	}

	toolkit.Add(tk, policy.RiskNone, &mcp.Tool{
		Name:        "list_pending_changes",
		Description: "List proposed changes that are waiting for human approval or ready to apply, newest first. Set include_closed to also see applied, failed, rejected, cancelled and expired ones.",
		InputSchema: toolkit.InputSchema[ListInput](tk, optionalEnv),
		Annotations: toolkit.ReadOnly("List changes"),
	}, t.List)

	toolkit.Add(tk, policy.RiskNone, &mcp.Tool{
		Name:        "get_change",
		Description: "Show one change in full: summary, reason, diff, warnings, policy decision, who approved or rejected it, its status and result, and what to do next.",
		InputSchema: toolkit.InputSchema[IDInput](tk, nil),
		Annotations: toolkit.ReadOnly("Get change"),
	}, t.Get)

	toolkit.Add(tk, policy.RiskNone, &mcp.Tool{
		Name: "apply_change",
		Description: "Apply an approved change. Refuses if it is still waiting for human approval, expired, rejected, " +
			"already applied, modified after approval, or no longer allowed by the policy; and fails without changing " +
			"anything if the live resource changed since the proposal (then propose again). After applying, verify the " +
			"outcome with the read tools.",
		InputSchema: toolkit.InputSchema[IDInput](tk, nil),
		Annotations: toolkit.Mutates("Apply change"),
	}, t.Apply)

	toolkit.Add(tk, policy.RiskNone, &mcp.Tool{
		Name:        "cancel_change",
		Description: "Withdraw a pending or approved change so it can no longer be applied, e.g. when it is superseded or no longer needed.",
		InputSchema: toolkit.InputSchema[CancelInput](tk, nil),
		Annotations: toolkit.Bookkeeping("Cancel change"),
	}, t.Cancel)

	toolkit.Add(tk, policy.RiskNone, &mcp.Tool{
		Name:        "get_audit_log",
		Description: "Read the audit log, newest first: every tool call with its arguments (redacted), status (ok, error, or denied by policy), the change it concerned and who approved it, plus approvals and rejections made with devops-approve.",
		InputSchema: toolkit.InputSchema[AuditInput](tk, func(p map[string]*jsonschema.Schema) {
			optionalEnv(p)
			p["status"].Enum = []any{audit.StatusOK, audit.StatusError, audit.StatusDenied}
		}),
		Annotations: toolkit.ReadOnly("Audit log"),
	}, t.Audit)
}
