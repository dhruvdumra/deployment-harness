// Package changes records proposed infrastructure changes and moves them
// through review:
//
//	propose ──► pending ──(human approves)──► approved ──► applying ──► applied | failed
//	   │                                         ▲
//	   └──────(policy allows: auto-approved)─────┘
//
// pending and approved changes can also be rejected (by a human) or
// cancelled, and they expire after the policy's change_ttl.
//
// What a reviewer approves is pinned by a digest of the proposal, so a change
// edited after approval no longer applies. Before applying, the live state is
// re-checked against the state the change was proposed against.
package changes

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/policy"
)

// Status of a change.
type Status string

const (
	StatusPending   Status = "pending"   // waiting for a human to approve
	StatusApproved  Status = "approved"  // may be applied
	StatusApplying  Status = "applying"  // apply in progress
	StatusApplied   Status = "applied"   // done
	StatusFailed    Status = "failed"    // apply failed, or the live state drifted
	StatusRejected  Status = "rejected"  // a human said no
	StatusCancelled Status = "cancelled" // withdrawn before it was applied
	// Derived statuses, never stored:
	StatusExpired Status = "expired" // pending or approved past its expiry
	StatusInvalid Status = "invalid" // unreadable, or modified after it was proposed
)

// Open reports whether a change in this status can still be approved or applied.
func (s Status) Open() bool { return s == StatusPending || s == StatusApproved }

// stored reports whether s is a status a record may hold.
func (s Status) stored() bool {
	switch s {
	case StatusPending, StatusApproved, StatusApplying, StatusApplied, StatusFailed, StatusRejected, StatusCancelled:
		return true
	}
	return false
}

// Target is the resource a change acts on.
type Target struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

func (t Target) String() string {
	kind := strings.ToLower(t.Kind)
	if t.Namespace == "" {
		return kind + " " + t.Name
	}
	return kind + " " + t.Namespace + "/" + t.Name
}

// Review records who approved, rejected or cancelled a change, and when.
type Review struct {
	By   string    `json:"by"`
	At   time.Time `json:"at"`
	Note string    `json:"note,omitempty"`
	// Auto marks an approval granted by policy rather than by a person.
	Auto bool `json:"auto,omitempty"`
	// Digest is the proposal digest the reviewer saw.
	Digest string `json:"digest,omitempty"`
}

// Change is one proposed change and its review history.
type Change struct {
	// The proposal. Everything here is covered by Digest.
	ID            string          `json:"id"`
	Tool          string          `json:"tool"`
	Action        string          `json:"action"`
	Env           string          `json:"env"`
	Context       string          `json:"context,omitempty"`
	Target        Target          `json:"target"`
	Risk          policy.Risk     `json:"risk"`
	Summary       string          `json:"summary"`
	Reason        string          `json:"reason"`
	Diff          string          `json:"diff,omitempty"`
	Warnings      []string        `json:"warnings,omitempty"`
	Undo          string          `json:"undo,omitempty"`
	Params        json.RawMessage `json:"params,omitempty"`
	Preconditions json.RawMessage `json:"preconditions,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	ExpiresAt     time.Time       `json:"expires_at"`
	Digest        string          `json:"digest"`

	// Review state.
	Status       Status          `json:"status"`
	Policy       policy.Decision `json:"policy"`
	Approval     *Review         `json:"approval,omitempty"`
	Rejection    *Review         `json:"rejection,omitempty"`
	Cancellation *Review         `json:"cancellation,omitempty"`
	AppliedAt    *time.Time      `json:"applied_at,omitempty"`
	Result       string          `json:"result,omitempty"`
	Error        string          `json:"error,omitempty"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// ComputeDigest hashes the proposal fields. It is stable across a JSON
// round trip, so a stored change can be checked against its Digest.
func (c *Change) ComputeDigest() string {
	view := struct {
		ID, Tool, Action, Env, Context string
		Target                         Target
		Risk                           policy.Risk
		Summary, Reason, Diff, Undo    string
		Warnings                       []string
		Params, Preconditions          json.RawMessage
		CreatedAt, ExpiresAt           time.Time
	}{
		c.ID, c.Tool, c.Action, c.Env, c.Context, c.Target, c.Risk,
		c.Summary, c.Reason, c.Diff, c.Undo, nilIfEmpty(c.Warnings),
		rawOrNil(c.Params), rawOrNil(c.Preconditions), c.CreatedAt.UTC(), c.ExpiresAt.UTC(),
	}
	b, err := json.Marshal(view)
	if err != nil {
		return "" // unreachable: every field is plain data
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

func rawOrNil(r json.RawMessage) json.RawMessage {
	if len(r) == 0 || string(r) == "null" {
		return nil
	}
	return r
}

// IntegrityError means a change record was modified after it was written.
type IntegrityError struct {
	ID, Problem string
}

func (e *IntegrityError) Error() string {
	return fmt.Sprintf("change %s failed its integrity check (%s); it can no longer be approved or applied. Propose the change again", e.ID, e.Problem)
}

// CheckIntegrity verifies that the proposal still matches its digest and
// that any approval was given for this exact proposal.
func (c *Change) CheckIntegrity() error {
	if c.Status == StatusInvalid {
		return &IntegrityError{ID: c.ID, Problem: c.Error}
	}
	if !c.Status.stored() {
		return &IntegrityError{ID: c.ID, Problem: fmt.Sprintf("unknown status %q", c.Status)}
	}
	if c.Digest == "" || c.ComputeDigest() != c.Digest {
		return &IntegrityError{ID: c.ID, Problem: "the proposal was modified after it was created"}
	}
	if c.Approval != nil && c.Approval.Digest != c.Digest {
		return &IntegrityError{ID: c.ID, Problem: "the approval was given for a different proposal"}
	}
	return nil
}

// EffectiveStatus is the status as of now: open changes past their expiry
// are expired, and records failing the integrity check are invalid.
func (c *Change) EffectiveStatus(now time.Time) Status {
	if c.CheckIntegrity() != nil {
		return StatusInvalid
	}
	if c.Status.Open() && !now.Before(c.ExpiresAt) {
		return StatusExpired
	}
	return c.Status
}

// ApprovedBy names the approver, or "" if the change is not approved.
func (c *Change) ApprovedBy() string {
	if c.Approval == nil {
		return ""
	}
	return c.Approval.By
}

// AutoApproved reports whether the approval came from policy, not a person.
func (c *Change) AutoApproved() bool { return c.Approval != nil && c.Approval.Auto }

var idRE = regexp.MustCompile(`^chg_[a-z2-7]{8}$`)

// ValidID reports whether id is well-formed. IDs become file names, so
// anything else is rejected before it reaches the file system.
func ValidID(id string) bool { return idRE.MatchString(id) }

var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewID returns a random change ID such as chg_k7d2mq4x (40 random bits).
func NewID() (string, error) {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "chg_" + strings.ToLower(idEncoding.EncodeToString(b)), nil
}
