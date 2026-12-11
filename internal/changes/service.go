package changes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/redact"
)

// Applier carries out changes of one action, such as "k8s.scale".
type Applier interface {
	// Verify re-reads the live state. It returns a *DriftError if the state
	// no longer matches what the change was proposed against, and any other
	// error if the state could not be read.
	Verify(ctx context.Context, c *Change) error
	// Apply makes the change and returns a short description of the result.
	Apply(ctx context.Context, c *Change) (string, error)
}

// DriftError means the live state changed since the proposal, so the diff
// the reviewer saw is no longer what applying would do.
type DriftError struct{ Detail string }

func (e *DriftError) Error() string { return e.Detail }

// Drift returns a *DriftError.
func Drift(format string, args ...any) error {
	return &DriftError{Detail: fmt.Sprintf(format, args...)}
}

// AwaitingApprovalError is returned when applying a change that a human has
// not approved yet. Its message tells the agent what to do next.
type AwaitingApprovalError struct{ ID string }

func (e *AwaitingApprovalError) Error() string {
	return fmt.Sprintf("change %s is waiting for human approval. Show the user its summary and diff (get_change) "+
		"and ask them to run `devops-approve %s` in their own terminal. Never run devops-approve yourself. "+
		"Call apply_change again once they have approved it.", e.ID, e.ID)
}

// Proposal is what a propose_* tool submits.
type Proposal struct {
	Tool   string // e.g. propose_k8s_scale
	Action string // selects the Applier, e.g. k8s.scale
	Env    string
	// Context identifies where the change applies (for Kubernetes, the
	// kubectl context); the Applier checks it is unchanged before applying.
	Context  string
	Target   Target
	Risk     policy.Risk // the tool's risk, possibly raised for this call
	Summary  string      // one line, e.g. "Scale deployment demo/web from 2 to 4 replicas"
	Reason   string      // why, in the agent's words
	Diff     string
	Warnings []string
	Undo     string // how to revert the change once applied
	// Action-specific data, stored as JSON.
	Params        any
	Preconditions any
}

// Filter selects changes in List.
type Filter struct {
	Env      string
	Statuses []Status // effective statuses; empty means all
	Limit    int      // 0 means no limit
}

// Service is the change workflow: it applies the policy and moves changes
// through their statuses. devops-mcp and devops-approve each build one over
// the same Store.
type Service struct {
	cfg      *config.Config
	policy   *policy.Policy
	store    *Store
	appliers map[string]Applier
	// Now is the clock; tests replace it.
	Now func() time.Time
}

// NewService returns a Service.
func NewService(cfg *config.Config, pol *policy.Policy, store *Store) *Service {
	return &Service{cfg: cfg, policy: pol, store: store, appliers: map[string]Applier{}, Now: time.Now}
}

// Policy returns the policy in force.
func (s *Service) Policy() *policy.Policy { return s.policy }

// Store returns the underlying store.
func (s *Service) Store() *Store { return s.store }

// RegisterApplier makes action applicable.
func (s *Service) RegisterApplier(action string, a Applier) { s.appliers[action] = a }

func (s *Service) now() time.Time { return s.Now().UTC() }

// Check evaluates the policy for a call. A denial is returned as a
// *policy.DeniedError along with the decision.
func (s *Service) Check(tool, env string, risk policy.Risk, t Target) (policy.Decision, error) {
	e, err := s.cfg.Env(env)
	if err != nil {
		return policy.Decision{}, err
	}
	d := s.policy.Decide(policy.Request{
		Tool: tool, Env: env, Autonomy: string(e.Autonomy), Risk: risk,
		Namespace: t.Namespace, Kind: t.Kind, Name: t.Name,
	})
	if d.Effect == policy.Deny {
		return d, &policy.DeniedError{Tool: tool, Env: env, Decision: d}
	}
	return d, nil
}

// Propose records a change. If the policy allows it outright it is approved
// at once (by "policy"); otherwise it waits for a human.
func (s *Service) Propose(p Proposal) (*Change, error) {
	d, err := s.Check(p.Tool, p.Env, p.Risk, p.Target)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.Reason) == "" {
		return nil, errors.New("reason is required: say why the change is needed (in prod, include the blast radius and the rollback plan)")
	}
	params, err := marshalRaw(p.Params)
	if err != nil {
		return nil, fmt.Errorf("encoding params: %w", err)
	}
	pre, err := marshalRaw(p.Preconditions)
	if err != nil {
		return nil, fmt.Errorf("encoding preconditions: %w", err)
	}
	now := s.now()
	c := &Change{
		Tool: p.Tool, Action: p.Action, Env: p.Env, Context: p.Context, Target: p.Target,
		Risk: d.Risk, Summary: p.Summary, Reason: strings.TrimSpace(p.Reason), Diff: p.Diff,
		Warnings: nilIfEmpty(p.Warnings), Undo: p.Undo, Params: params, Preconditions: pre,
		CreatedAt: now, ExpiresAt: now.Add(s.policy.ChangeTTL),
		Status: StatusPending, Policy: d, UpdatedAt: now,
	}
	for range 5 {
		if c.ID, err = NewID(); err != nil {
			return nil, err
		}
		c.Digest = c.ComputeDigest()
		if d.Effect == policy.Allow {
			c.Status = StatusApproved
			c.Approval = &Review{By: "policy", At: now, Auto: true, Note: d.Reason, Digest: c.Digest}
		}
		if err = s.store.Create(c); err == nil {
			return c, nil
		}
	}
	return nil, err
}

func marshalRaw(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return rawOrNil(b), nil
}

// Get returns one change.
func (s *Service) Get(id string) (*Change, error) { return s.store.Get(id) }

// Resolve turns a full ID or a unique prefix (with or without "chg_", at
// least 4 characters) into a change ID.
func (s *Service) Resolve(ref string) (string, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if ValidID(ref) {
		return ref, nil
	}
	prefix := "chg_" + strings.TrimPrefix(ref, "chg_")
	if len(prefix) < len("chg_")+4 {
		return "", fmt.Errorf("%w: %q (give the change ID, or at least 4 of its characters)", ErrNotFound, ref)
	}
	all, err := s.store.List()
	if err != nil {
		return "", err
	}
	var matches []string
	for _, c := range all {
		if strings.HasPrefix(c.ID, prefix) {
			matches = append(matches, c.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %s", ErrNotFound, ref)
	case 1:
		return matches[0], nil
	}
	return "", fmt.Errorf("%q is ambiguous: %s", ref, strings.Join(matches, ", "))
}

// List returns changes matching f, newest first.
func (s *Service) List(f Filter) ([]*Change, error) {
	all, err := s.store.List()
	if err != nil {
		return nil, err
	}
	now := s.now()
	var out []*Change
	for _, c := range all {
		if f.Env != "" && c.Env != f.Env {
			continue
		}
		if len(f.Statuses) > 0 && !slices.Contains(f.Statuses, c.EffectiveStatus(now)) {
			continue
		}
		out = append(out, c)
		if f.Limit > 0 && len(out) == f.Limit {
			break
		}
	}
	return out, nil
}

// statusError explains why a change can't move from status st.
func (s *Service) statusError(c *Change, st Status, verb string) error {
	switch st {
	case StatusExpired:
		return fmt.Errorf("change %s expired at %s (changes are valid for %s); propose it again so it is checked against the current state",
			c.ID, c.ExpiresAt.Format(time.RFC3339), s.policy.ChangeTTL)
	case StatusApplied:
		when := ""
		if c.AppliedAt != nil {
			when = " at " + c.AppliedAt.Format(time.RFC3339)
		}
		return fmt.Errorf("change %s was already applied%s", c.ID, when)
	case StatusApplying:
		return fmt.Errorf("change %s is being applied right now", c.ID)
	case StatusFailed:
		return fmt.Errorf("change %s already failed (%s); propose a new change if it is still needed", c.ID, c.Error)
	case StatusRejected:
		msg := fmt.Sprintf("change %s was rejected", c.ID)
		if c.Rejection != nil {
			msg += " by " + c.Rejection.By
			if c.Rejection.Note != "" {
				msg += ": " + c.Rejection.Note
			}
		}
		return errors.New(msg + ". Do not propose it again unless the user asks")
	case StatusCancelled:
		return fmt.Errorf("change %s was cancelled", c.ID)
	case StatusInvalid:
		return c.CheckIntegrity()
	}
	return fmt.Errorf("change %s is %s and cannot be %s", c.ID, st, verb)
}

// Reviewer is the person approving or rejecting a change.
type Reviewer struct {
	By   string // who, e.g. alice@laptop
	Note string
	// Seen is the digest of the proposal as it was shown to the reviewer.
	// When set, the decision is refused if the stored proposal has changed
	// since, so a person can only approve exactly what they looked at.
	Seen string
}

func (r Reviewer) check(c *Change) error {
	if r.Seen != "" && r.Seen != c.Digest {
		return fmt.Errorf("change %s was modified after it was shown to you; review it again", c.ID)
	}
	return nil
}

// Approve records a human approval. It also upgrades an automatic approval
// to a human one, which is needed if the policy got stricter after the
// change was proposed.
func (s *Service) Approve(id string, r Reviewer) (*Change, error) {
	return s.store.Update(id, func(c *Change) error {
		now := s.now()
		switch st := c.EffectiveStatus(now); {
		case st == StatusPending, st == StatusApproved && c.AutoApproved():
		case st == StatusApproved:
			return fmt.Errorf("change %s is already approved by %s", c.ID, c.ApprovedBy())
		default:
			return s.statusError(c, st, "approved")
		}
		if err := r.check(c); err != nil {
			return err
		}
		if _, err := s.Check(c.Tool, c.Env, c.Risk, c.Target); err != nil {
			return fmt.Errorf("cannot approve change %s: %w", c.ID, err)
		}
		c.Status = StatusApproved
		c.Approval = &Review{By: r.By, At: now, Note: r.Note, Digest: c.Digest}
		c.UpdatedAt = now
		return nil
	})
}

// Reject records a human rejection.
func (s *Service) Reject(id string, r Reviewer) (*Change, error) {
	return s.store.Update(id, func(c *Change) error {
		now := s.now()
		if st := c.EffectiveStatus(now); !st.Open() {
			return s.statusError(c, st, "rejected")
		}
		if err := r.check(c); err != nil {
			return err
		}
		c.Status = StatusRejected
		c.Rejection = &Review{By: r.By, At: now, Note: r.Note, Digest: c.Digest}
		c.UpdatedAt = now
		return nil
	})
}

// Cancel withdraws a change that has not been applied.
func (s *Service) Cancel(id, by, note string) (*Change, error) {
	return s.store.Update(id, func(c *Change) error {
		now := s.now()
		if st := c.EffectiveStatus(now); !st.Open() {
			return s.statusError(c, st, "cancelled")
		}
		c.Status = StatusCancelled
		c.Cancellation = &Review{By: by, At: now, Note: note}
		c.UpdatedAt = now
		return nil
	})
}

// Apply carries out an approved change. It re-checks, in order: the record's
// integrity, its status and expiry, the current policy (which may have got
// stricter since the proposal) and, through the Applier, the live state.
// The change is claimed (status applying) under the store lock first, so
// concurrent calls can't apply it twice.
func (s *Service) Apply(ctx context.Context, id string) (*Change, error) {
	var applier Applier
	c, err := s.store.Update(id, func(c *Change) error {
		now := s.now()
		switch st := c.EffectiveStatus(now); st {
		case StatusApproved:
		case StatusPending:
			return &AwaitingApprovalError{ID: c.ID}
		default:
			return s.statusError(c, st, "applied")
		}
		d, err := s.Check(c.Tool, c.Env, c.Risk, c.Target)
		if err != nil {
			return err
		}
		if d.Effect == policy.NeedsApproval && c.AutoApproved() {
			return fmt.Errorf("the policy now requires human approval for change %s (%s). %w",
				c.ID, d.Reason, &AwaitingApprovalError{ID: c.ID})
		}
		a, ok := s.appliers[c.Action]
		if !ok {
			return fmt.Errorf("change %s has action %q, which this server cannot apply (is its module enabled?)", c.ID, c.Action)
		}
		applier = a
		c.Status = StatusApplying
		c.UpdatedAt = now
		return nil
	})
	if err != nil {
		return c, err
	}

	if verr := applier.Verify(ctx, c); verr != nil {
		var drift *DriftError
		if errors.As(verr, &drift) {
			err := fmt.Errorf("the live state changed since change %s was proposed: %s. Nothing was applied; investigate, then propose a new change", c.ID, drift.Detail)
			return s.finish(id, "", err)
		}
		// Couldn't read the state: nothing happened, so it can be retried.
		if c2, uerr := s.store.Update(id, func(c *Change) error {
			c.Status = StatusApproved
			c.UpdatedAt = s.now()
			return nil
		}); uerr == nil {
			c = c2
		}
		return c, fmt.Errorf("could not verify the live state before applying change %s, so nothing was applied (the change is still approved; retry apply_change): %w", id, verr)
	}
	result, aerr := applier.Apply(ctx, c)
	if aerr != nil {
		aerr = fmt.Errorf("applying change %s failed: %w", id, aerr)
	}
	return s.finish(id, result, aerr)
}

func (s *Service) finish(id, result string, applyErr error) (*Change, error) {
	c, err := s.store.Update(id, func(c *Change) error {
		now := s.now()
		c.UpdatedAt = now
		if applyErr != nil {
			c.Status = StatusFailed
			c.Error = redact.String(applyErr.Error())
			return nil
		}
		c.Status = StatusApplied
		c.AppliedAt = &now
		c.Result = redact.String(result)
		return nil
	})
	if err != nil {
		return c, errors.Join(applyErr, fmt.Errorf("recording the outcome of change %s: %w", id, err))
	}
	return c, applyErr
}
