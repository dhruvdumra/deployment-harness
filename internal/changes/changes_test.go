package changes

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
)

const testConfig = `
environments:
  dev:     {k8s_context: kind-dev, autonomy: high}
  staging: {k8s_context: kind-staging, autonomy: medium}
  prod:    {k8s_context: kind-prod, autonomy: low}
`

var t0 = time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)

type fakeApplier struct {
	verifyErr error
	applyErr  error
	applied   atomic.Int32
	delay     time.Duration
}

func (f *fakeApplier) Verify(context.Context, *Change) error { return f.verifyErr }

func (f *fakeApplier) Apply(context.Context, *Change) (string, error) {
	time.Sleep(f.delay)
	f.applied.Add(1)
	if f.applyErr != nil {
		return "", f.applyErr
	}
	return "deployment.apps/web scaled", nil
}

type env struct {
	svc     *Service
	applier *fakeApplier
	dir     string
	clock   *time.Time
}

func newEnv(t *testing.T, policyYAML string) *env {
	t.Helper()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	pol := policy.Default()
	if policyYAML != "" {
		if pol, err = policy.Parse([]byte(policyYAML)); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "changes")
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{svc: NewService(cfg, pol, store), applier: &fakeApplier{}, dir: dir}
	now := t0
	e.clock = &now
	e.svc.Now = func() time.Time { return *e.clock }
	e.svc.RegisterApplier("k8s.scale", e.applier)
	return e
}

// sibling returns another Service over the same directory, as devops-approve
// would build in its own process.
func (e *env) sibling(t *testing.T, policyYAML string) *Service {
	t.Helper()
	other := newEnv(t, policyYAML)
	store, err := OpenStore(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(e.svc.cfg, other.svc.policy, store)
	svc.Now = e.svc.Now
	svc.RegisterApplier("k8s.scale", e.applier)
	return svc
}

func proposal(envName string) Proposal {
	return Proposal{
		Tool: "propose_k8s_scale", Action: "k8s.scale", Env: envName, Context: "kind-" + envName,
		Target:  Target{Kind: "Deployment", Namespace: "demo", Name: "web"},
		Risk:    policy.RiskWrite,
		Summary: "Scale deployment demo/web from 2 to 4 replicas",
		Reason:  "p99 latency doubled since the traffic spike; 4 replicas restore headroom",
		Diff:    "-replicas: 2\n+replicas: 4\n",
		Undo:    "propose_k8s_scale replicas=2",
		Params:  map[string]int{"replicas": 4}, Preconditions: map[string]any{"generation": 7, "replicas": 2},
	}
}

func mustPropose(t *testing.T, e *env, envName string) *Change {
	t.Helper()
	c, err := e.svc.Propose(proposal(envName))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestProposeAutoApprovesWhenPolicyAllows(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "dev")
	if c.Status != StatusApproved || !c.AutoApproved() || c.ApprovedBy() != "policy" {
		t.Errorf("dev (autonomy high) write should be auto-approved: %+v %+v", c.Status, c.Approval)
	}
	if !ValidID(c.ID) || c.Digest == "" || c.Policy.Effect != policy.Allow {
		t.Errorf("change = %+v", c)
	}
	if !c.ExpiresAt.Equal(t0.Add(policy.DefaultChangeTTL)) {
		t.Errorf("expires = %s", c.ExpiresAt)
	}
	st, err := os.Stat(filepath.Join(e.dir, c.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 { // Windows has no Unix modes
		t.Errorf("change files must be owner-only, got %v", st.Mode().Perm())
	}
	if err := c.CheckIntegrity(); err != nil {
		t.Error(err)
	}
}

func TestProposeNeedsApprovalInProd(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "prod")
	if c.Status != StatusPending || c.Approval != nil || c.Policy.Effect != policy.NeedsApproval {
		t.Errorf("prod write should wait for a human: %+v", c)
	}
	if !strings.Contains(c.Policy.Reason, `autonomy "low"`) {
		t.Errorf("policy reason = %q", c.Policy.Reason)
	}
}

func TestProposeDenied(t *testing.T) {
	e := newEnv(t, "")
	p := proposal("dev")
	p.Target.Namespace = "kube-system"
	_, err := e.svc.Propose(p)
	var denied *policy.DeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("err = %v, want a policy denial", err)
	}
	p = proposal("prod")
	p.Risk = policy.RiskDestructive
	if _, err := e.svc.Propose(p); !errors.As(err, &denied) {
		t.Errorf("destructive in prod: err = %v", err)
	}
	if all, _ := e.svc.List(Filter{}); len(all) != 0 {
		t.Errorf("denied proposals must not be stored, got %d", len(all))
	}
}

func TestProposeRequiresReasonAndKnownEnv(t *testing.T) {
	e := newEnv(t, "")
	p := proposal("dev")
	p.Reason = "  "
	if _, err := e.svc.Propose(p); err == nil || !strings.Contains(err.Error(), "reason is required") {
		t.Errorf("err = %v", err)
	}
	if _, err := e.svc.Propose(proposal("qa")); err == nil || !strings.Contains(err.Error(), "unknown env") {
		t.Errorf("err = %v", err)
	}
}

func TestApprovalGate(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "prod")

	_, err := e.svc.Apply(context.Background(), c.ID)
	var awaiting *AwaitingApprovalError
	if !errors.As(err, &awaiting) || !strings.Contains(err.Error(), "devops-approve "+c.ID) {
		t.Fatalf("applying a pending change: err = %v", err)
	}
	if e.applier.applied.Load() != 0 {
		t.Fatal("applier ran without approval")
	}
	if got, _ := e.svc.Get(c.ID); got.Status != StatusPending {
		t.Errorf("status = %s", got.Status)
	}

	// devops-approve runs in another process over the same directory.
	approver := e.sibling(t, "")
	approved, err := approver.Approve(c.ID, Reviewer{By: "alice@laptop", Note: "checked the diff"})
	if err != nil {
		t.Fatal(err)
	}
	if approved.Status != StatusApproved || approved.ApprovedBy() != "alice@laptop" || approved.AutoApproved() {
		t.Errorf("approval = %+v", approved.Approval)
	}

	*e.clock = e.clock.Add(time.Minute)
	applied, err := e.svc.Apply(context.Background(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Status != StatusApplied || applied.Result != "deployment.apps/web scaled" || applied.AppliedAt == nil {
		t.Errorf("applied = %+v", applied)
	}
	if _, err := e.svc.Apply(context.Background(), c.ID); err == nil || !strings.Contains(err.Error(), "already applied") {
		t.Errorf("second apply: %v", err)
	}
	if n := e.applier.applied.Load(); n != 1 {
		t.Errorf("applied %d times", n)
	}
}

func TestExpiry(t *testing.T) {
	e := newEnv(t, "")
	pending := mustPropose(t, e, "prod")
	auto := mustPropose(t, e, "dev")
	*e.clock = t0.Add(policy.DefaultChangeTTL)

	if _, err := e.svc.Approve(pending.ID, Reviewer{By: "alice"}); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("approving an expired change: %v", err)
	}
	if _, err := e.svc.Apply(context.Background(), auto.ID); err == nil || !strings.Contains(err.Error(), "propose it again") {
		t.Errorf("applying an expired change: %v", err)
	}
	open, _ := e.svc.List(Filter{Statuses: []Status{StatusPending, StatusApproved}})
	if len(open) != 0 {
		t.Errorf("expired changes listed as open: %d", len(open))
	}
	all, _ := e.svc.List(Filter{})
	for _, c := range all {
		if st := c.EffectiveStatus(*e.clock); st != StatusExpired {
			t.Errorf("%s status = %s", c.ID, st)
		}
	}
	if e.applier.applied.Load() != 0 {
		t.Error("expired change was applied")
	}
}

func TestTamperingAfterApprovalIsDetected(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "prod")
	if _, err := e.svc.Approve(c.ID, Reviewer{By: "alice"}); err != nil {
		t.Fatal(err)
	}
	// Someone edits the approved record to ask for more replicas.
	path := filepath.Join(e.dir, c.ID+".json")
	data, _ := os.ReadFile(path)
	data = []byte(strings.Replace(string(data), `"replicas": 4`, `"replicas": 400`, 1))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Apply(context.Background(), c.ID)
	var integrity *IntegrityError
	if !errors.As(err, &integrity) {
		t.Fatalf("err = %v, want an integrity error", err)
	}
	if e.applier.applied.Load() != 0 {
		t.Error("tampered change was applied")
	}
	all, _ := e.svc.List(Filter{Statuses: []Status{StatusInvalid}})
	if len(all) != 1 {
		t.Errorf("tampered change should list as invalid")
	}
	// Re-pointing the approval at another proposal is caught too.
	c2 := mustPropose(t, e, "prod")
	if _, err := e.svc.Approve(c2.ID, Reviewer{By: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Store().Update(c2.ID, func(c *Change) error {
		c.Approval.Digest = "sha256:0000"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Apply(context.Background(), c2.ID); !errors.As(err, &integrity) {
		t.Errorf("approval for another digest: err = %v", err)
	}
}

func TestApprovalIsPinnedToTheReviewedProposal(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "prod")
	seen := c.Digest

	// The record is replaced between display and approval: same ID, a
	// different (internally consistent) proposal.
	swapped := *c
	swapped.Summary = "Scale deployment demo/web from 2 to 0 replicas"
	swapped.Digest = swapped.ComputeDigest()
	if err := e.svc.store.write(&swapped); err != nil {
		t.Fatal(err)
	}
	for name, decide := range map[string]func(string, Reviewer) (*Change, error){
		"approve": e.svc.Approve, "reject": e.svc.Reject,
	} {
		_, err := decide(c.ID, Reviewer{By: "alice", Seen: seen})
		if err == nil || !strings.Contains(err.Error(), "modified after it was shown to you") {
			t.Errorf("%s with a stale digest: err = %v", name, err)
		}
	}
	if got, _ := e.svc.Get(c.ID); got.Status != StatusPending {
		t.Errorf("status = %s, want pending", got.Status)
	}
	if _, err := e.svc.Approve(c.ID, Reviewer{By: "alice", Seen: swapped.Digest}); err != nil {
		t.Errorf("approving what was shown: %v", err)
	}
}

func TestDriftFailsTheChange(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "dev")
	e.applier.verifyErr = Drift("deployment spec changed (generation 7 → 8)")
	got, err := e.svc.Apply(context.Background(), c.ID)
	if err == nil || !strings.Contains(err.Error(), "generation 7 → 8") || !strings.Contains(err.Error(), "Nothing was applied") {
		t.Fatalf("err = %v", err)
	}
	if got.Status != StatusFailed || e.applier.applied.Load() != 0 {
		t.Errorf("status=%s applied=%d", got.Status, e.applier.applied.Load())
	}
}

func TestVerifyErrorKeepsTheChangeApproved(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "dev")
	e.applier.verifyErr = errors.New("the server has asked for the client to provide credentials")
	got, err := e.svc.Apply(context.Background(), c.ID)
	if err == nil || !strings.Contains(err.Error(), "still approved") {
		t.Fatalf("err = %v", err)
	}
	if got.Status != StatusApproved {
		t.Errorf("status = %s, want approved so it can be retried", got.Status)
	}
	e.applier.verifyErr = nil
	if _, err := e.svc.Apply(context.Background(), c.ID); err != nil {
		t.Errorf("retry: %v", err)
	}
}

func TestApplyErrorIsRecordedRedacted(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "dev")
	e.applier.applyErr = errors.New("Unauthorized: token=abcdef0123456789secret")
	got, err := e.svc.Apply(context.Background(), c.ID)
	if err == nil || got.Status != StatusFailed {
		t.Fatalf("status=%s err=%v", got.Status, err)
	}
	if strings.Contains(got.Error, "abcdef0123456789secret") || !strings.Contains(got.Error, "[REDACTED]") {
		t.Errorf("stored error = %q", got.Error)
	}
}

func TestStricterPolicyAfterAutoApproval(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "dev") // auto-approved under the default policy

	strict := e.sibling(t, "rules: {high: {write: needs_approval}}")
	_, err := strict.Apply(context.Background(), c.ID)
	var awaiting *AwaitingApprovalError
	if !errors.As(err, &awaiting) || !strings.Contains(err.Error(), "now requires human approval") {
		t.Fatalf("err = %v", err)
	}
	if _, err := strict.Approve(c.ID, Reviewer{By: "alice"}); err != nil {
		t.Fatalf("a human can upgrade an automatic approval: %v", err)
	}
	if _, err := strict.Apply(context.Background(), c.ID); err != nil {
		t.Errorf("apply after human approval: %v", err)
	}
}

func TestPolicyDenialAfterProposal(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "prod")
	locked := e.sibling(t, "deny_always: [{env: prod}]")
	var denied *policy.DeniedError
	if _, err := locked.Approve(c.ID, Reviewer{By: "alice"}); !errors.As(err, &denied) {
		t.Errorf("approve under a denying policy: %v", err)
	}
	if _, err := e.svc.Approve(c.ID, Reviewer{By: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := locked.Apply(context.Background(), c.ID); !errors.As(err, &denied) {
		t.Errorf("apply under a denying policy: %v", err)
	}
}

func TestRejectAndCancel(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "prod")
	if _, err := e.svc.Reject(c.ID, Reviewer{By: "bob", Note: "not during the freeze"}); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Apply(context.Background(), c.ID)
	if err == nil || !strings.Contains(err.Error(), "rejected by bob: not during the freeze") {
		t.Errorf("err = %v", err)
	}
	if _, err := e.svc.Approve(c.ID, Reviewer{By: "alice"}); err == nil {
		t.Error("a rejected change must not be approvable")
	}

	c2 := mustPropose(t, e, "dev")
	got, err := e.svc.Cancel(c2.ID, "agent", "superseded")
	if err != nil || got.Status != StatusCancelled || got.Cancellation.Note != "superseded" {
		t.Fatalf("cancel: %+v %v", got, err)
	}
	if _, err := e.svc.Cancel(c2.ID, "agent", ""); err == nil {
		t.Error("cancelling twice should fail")
	}
	if _, err := e.svc.Apply(context.Background(), c2.ID); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("err = %v", err)
	}
}

func TestUnknownActionLeavesChangeApproved(t *testing.T) {
	e := newEnv(t, "")
	p := proposal("dev")
	p.Action = "tf.apply"
	c, err := e.svc.Propose(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Apply(context.Background(), c.ID); err == nil || !strings.Contains(err.Error(), "cannot apply") {
		t.Errorf("err = %v", err)
	}
	if got, _ := e.svc.Get(c.ID); got.Status != StatusApproved {
		t.Errorf("status = %s", got.Status)
	}
}

func TestConcurrentAppliesRunOnce(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "dev")
	e.applier.delay = 20 * time.Millisecond
	other := e.sibling(t, "") // a second process
	var wg sync.WaitGroup
	var ok atomic.Int32
	for i := range 8 {
		svc := e.svc
		if i%2 == 1 {
			svc = other
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.Apply(context.Background(), c.ID); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || e.applier.applied.Load() != 1 {
		t.Errorf("successes=%d applies=%d, want 1 and 1", ok.Load(), e.applier.applied.Load())
	}
}

func TestApproveVersusCancelRace(t *testing.T) {
	for range 20 {
		e := newEnv(t, "")
		c := mustPropose(t, e, "prod")
		approver := e.sibling(t, "")
		var wg sync.WaitGroup
		var approveErr, cancelErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, approveErr = approver.Approve(c.ID, Reviewer{By: "alice"}) }()
		go func() { defer wg.Done(); _, cancelErr = e.svc.Cancel(c.ID, "agent", "") }()
		wg.Wait()
		final, _ := e.svc.Get(c.ID)
		switch {
		case approveErr == nil && cancelErr == nil:
			if final.Status != StatusCancelled {
				t.Fatalf("approved then cancelled, final = %s", final.Status)
			}
		case approveErr == nil:
			t.Fatalf("cancel failed although approval leaves the change open: %v", cancelErr)
		case cancelErr == nil:
			if final.Status != StatusCancelled || final.Approval != nil {
				t.Fatalf("final = %s approval = %+v", final.Status, final.Approval)
			}
		default:
			t.Fatalf("both failed: %v / %v", approveErr, cancelErr)
		}
	}
}

func TestResolve(t *testing.T) {
	e := newEnv(t, "")
	a := mustPropose(t, e, "dev")
	if id, err := e.svc.Resolve(a.ID); err != nil || id != a.ID {
		t.Errorf("full id: %s %v", id, err)
	}
	short := strings.TrimPrefix(a.ID, "chg_")[:5]
	if id, err := e.svc.Resolve(short); err != nil || id != a.ID {
		t.Errorf("prefix %s: %s %v", short, id, err)
	}
	if id, err := e.svc.Resolve("chg_" + short); err != nil || id != a.ID {
		t.Errorf("chg_ prefix: %s %v", id, err)
	}
	if _, err := e.svc.Resolve("ab"); !errors.Is(err, ErrNotFound) {
		t.Errorf("too short: %v", err)
	}
	if _, err := e.svc.Resolve("../../etc/passwd"); !errors.Is(err, ErrNotFound) {
		t.Errorf("path: %v", err)
	}
	// Two changes sharing a prefix.
	for _, id := range []string{"chg_aaaabbbb", "chg_aaaacccc"} {
		c := *a
		c.ID = id
		c.Digest = c.ComputeDigest()
		c.Approval = nil
		c.Status = StatusPending
		if err := e.svc.Store().Create(&c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.Resolve("aaaa"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("ambiguous: %v", err)
	}
}

func TestStoreListAndCorruptRecords(t *testing.T) {
	e := newEnv(t, "")
	first := mustPropose(t, e, "dev")
	*e.clock = e.clock.Add(time.Second)
	second := mustPropose(t, e, "prod")
	if err := os.WriteFile(filepath.Join(e.dir, "chg_zzzzzzzz.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, "notes.txt"), []byte("ignored"), 0o600); err != nil {
		t.Fatal(err)
	}
	all, err := e.svc.List(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range all {
		ids = append(ids, c.ID+":"+string(c.EffectiveStatus(*e.clock)))
	}
	want := second.ID + ":pending," + first.ID + ":approved,chg_zzzzzzzz:invalid"
	if strings.Join(ids, ",") != want {
		t.Errorf("list = %v, want %s", ids, want)
	}
	if got, _ := e.svc.List(Filter{Env: "prod"}); len(got) != 1 || got[0].ID != second.ID {
		t.Errorf("env filter: %v", got)
	}
	if got, _ := e.svc.List(Filter{Limit: 1}); len(got) != 1 {
		t.Errorf("limit: %d", len(got))
	}
	if _, err := e.svc.Get("chg_zzzzzzzz"); err == nil {
		t.Error("corrupt record should fail to load")
	}
	if _, err := e.svc.Get("chg_missing0"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
}

func TestDigestSurvivesRoundTrip(t *testing.T) {
	e := newEnv(t, "")
	c := mustPropose(t, e, "dev")
	loaded, err := e.svc.Get(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ComputeDigest() != c.Digest {
		t.Error("digest changed after a JSON round trip")
	}
	var params map[string]int
	if err := json.Unmarshal(loaded.Params, &params); err != nil || params["replicas"] != 4 {
		t.Errorf("params = %s", loaded.Params)
	}
}

func TestNewIDIsWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		id, err := NewID()
		if err != nil || !ValidID(id) || seen[id] {
			t.Fatalf("id %q err %v dup %v", id, err, seen[id])
		}
		seen[id] = true
	}
	for _, bad := range []string{"", "chg_", "chg_ABCDEFGH", "chg_abcdefg1", "chg_abcdefghi", "x/../chg_abcdefgh"} {
		if ValidID(bad) {
			t.Errorf("ValidID(%q) = true", bad)
		}
	}
}
