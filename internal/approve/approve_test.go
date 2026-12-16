package approve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
)

const testConfig = `
environments:
  dev:  {k8s_context: kind-dev, autonomy: high}
  prod: {k8s_context: kind-prod, autonomy: low}
`

// lab is a project directory shared by a proposing service (standing in for
// devops-mcp) and the devops-approve runs under test.
type lab struct {
	t       *testing.T
	cfgPath string
	cfg     *config.Config
	svc     *changes.Service
}

func newLab(t *testing.T) *lab {
	t.Helper()
	root := t.TempDir()
	cfgPath := filepath.Join(root, "config", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(testConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := changes.OpenStore(cfg.ChangesDir())
	if err != nil {
		t.Fatal(err)
	}
	return &lab{t: t, cfgPath: cfgPath, cfg: cfg, svc: changes.NewService(cfg, policy.Default(), store)}
}

func (l *lab) propose(env string, risk policy.Risk, reason string) *changes.Change {
	l.t.Helper()
	replicas := 4
	if risk == policy.RiskDestructive {
		replicas = 0
	}
	c, err := l.svc.Propose(changes.Proposal{
		Tool: "propose_k8s_scale", Action: "k8s.scale", Env: env, Context: "kind-" + env,
		Target:  changes.Target{Kind: "Deployment", Namespace: "demo", Name: "web"},
		Risk:    risk,
		Summary: "Scale deployment demo/web from 2 to " + string(rune('0'+replicas)) + " replicas",
		Reason:  reason,
		Diff:    "--- live\n+++ proposed\n@@ -1 +1 @@\n-replicas: 2\n+replicas: 4\n",
		Undo:    "propose_k8s_scale replicas=2",
	})
	if err != nil {
		l.t.Fatal(err)
	}
	return c
}

func (l *lab) get(id string) *changes.Change {
	l.t.Helper()
	c, err := l.svc.Get(id)
	if err != nil {
		l.t.Fatal(err)
	}
	return c
}

type result struct {
	code           int
	stdout, stderr string
}

// app returns an App as a person at a terminal would run it.
func (l *lab) app(stdin string) (*App, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return &App{
		Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &errOut,
		Getenv: func(string) string { return "" }, Interactive: true,
		User: "alice@laptop", Version: "test", PollInterval: 10 * time.Millisecond,
	}, &out, &errOut
}

func (l *lab) run(a *App, args ...string) result {
	l.t.Helper()
	out, errOut := a.Stdout.(*bytes.Buffer), a.Stderr.(*bytes.Buffer)
	code := a.Run(context.Background(), append(args, "-config", l.cfgPath))
	return result{code, out.String(), errOut.String()}
}

func (l *lab) auditEntries() []map[string]any {
	l.t.Helper()
	f, err := os.Open(l.cfg.AuditPath())
	if err != nil {
		l.t.Fatal(err)
	}
	defer f.Close()
	var entries []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e map[string]any
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			l.t.Fatal(err)
		}
		entries = append(entries, e)
	}
	return entries
}

func TestApproveAfterConfirmation(t *testing.T) {
	l := newLab(t)
	c := l.propose("prod", policy.RiskWrite, "p99 latency doubled; 4 replicas restore headroom")

	a, _, _ := l.app("y\n")
	r := l.run(a, c.ID, "-m", "diff looks right")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	for _, want := range []string{c.ID, "PENDING", "prod", "p99 latency doubled", "-replicas: 2", "+replicas: 4",
		"Approve " + c.ID + " in prod? [y/N]", "Approved " + c.ID + " as alice@laptop"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	got := l.get(c.ID)
	if got.Status != changes.StatusApproved || got.ApprovedBy() != "alice@laptop" || got.AutoApproved() ||
		got.Approval.Note != "diff looks right" {
		t.Errorf("approval = %+v", got.Approval)
	}

	entries := l.auditEntries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %v", entries)
	}
	e := entries[0]
	if e["tool"] != "devops-approve" || e["change_id"] != c.ID || e["approver"] != "alice@laptop" ||
		e["env"] != "prod" || e["decision"] != "needs_approval" || e["status"] != "ok" {
		t.Errorf("audit entry = %v", e)
	}
	if args, _ := e["args"].(map[string]any); args["action"] != "approve" || args["note"] != "diff looks right" {
		t.Errorf("audit args = %v", e["args"])
	}
}

func TestDecliningChangesNothing(t *testing.T) {
	for _, answer := range []string{"n\n", "\n", "nope\n", ""} {
		l := newLab(t)
		c := l.propose("prod", policy.RiskWrite, "reason")
		a, _, _ := l.app(answer)
		r := l.run(a, c.ID)
		if answer == "" { // EOF before an answer
			if r.code != 1 || !strings.Contains(r.stderr, "no answer (end of input); nothing changed") {
				t.Errorf("EOF: exit %d, stderr %q", r.code, r.stderr)
			}
		} else if r.code != 0 || !strings.Contains(r.stdout, "Nothing changed.") {
			t.Errorf("answer %q: exit %d, output:\n%s%s", answer, r.code, r.stdout, r.stderr)
		}
		if got := l.get(c.ID); got.Status != changes.StatusPending {
			t.Errorf("answer %q: status = %s", answer, got.Status)
		}
	}
}

func TestRefusesToRunInsideAnAgentShell(t *testing.T) {
	for _, marker := range []string{"CLAUDECODE", "CODEX_SANDBOX", "GEMINI_CLI", "AI_AGENT"} {
		for _, args := range [][]string{{"PLACEHOLDER"}, {"approve", "PLACEHOLDER"}, {"reject", "PLACEHOLDER"}, {"watch"}} {
			l := newLab(t)
			c := l.propose("prod", policy.RiskWrite, "reason")
			a, _, _ := l.app("y\n")
			a.Getenv = func(k string) string {
				if k == marker {
					return "1"
				}
				return ""
			}
			for i := range args {
				if args[i] == "PLACEHOLDER" {
					args[i] = c.ID
				}
			}
			r := l.run(a, args...)
			if r.code != 1 || !strings.Contains(r.stderr, "inside an AI agent's session ($"+marker+" is set)") {
				t.Errorf("%s %v: exit %d, stderr %q", marker, args, r.code, r.stderr)
			}
			if got := l.get(c.ID); got.Status != changes.StatusPending {
				t.Errorf("%s %v: status = %s", marker, args, got.Status)
			}
		}
	}

	// Reading is fine.
	l := newLab(t)
	c := l.propose("prod", policy.RiskWrite, "reason")
	for _, args := range [][]string{{"list"}, {"show", c.ID}, {}} {
		a, _, _ := l.app("")
		a.Getenv = func(k string) string { return map[string]string{"CLAUDECODE": "1"}[k] }
		if r := l.run(a, args...); r.code != 0 || !strings.Contains(r.stdout, c.ID) {
			t.Errorf("%v from an agent shell: exit %d\n%s%s", args, r.code, r.stdout, r.stderr)
		}
	}
}

func TestRefusesWhenAnAgentIsAnAncestor(t *testing.T) {
	for _, args := range [][]string{{"PLACEHOLDER"}, {"reject", "PLACEHOLDER"}, {"watch"}} {
		l := newLab(t)
		c := l.propose("prod", policy.RiskWrite, "reason")
		a, _, _ := l.app("y\n")
		// The agent cleared its environment variables, but it is still the
		// process that started devops-approve.
		a.FindAgent = func() (string, int, bool) { return "claude", 4242, true }
		for i := range args {
			if args[i] == "PLACEHOLDER" {
				args[i] = c.ID
			}
		}
		r := l.run(a, args...)
		if r.code != 1 || !strings.Contains(r.stderr, "claude, process 4242, started this command") {
			t.Errorf("%v: exit %d, stderr %q", args, r.code, r.stderr)
		}
		if got := l.get(c.ID); got.Status != changes.StatusPending {
			t.Errorf("%v: status = %s", args, got.Status)
		}
	}
}

func TestNeedsATerminal(t *testing.T) {
	l := newLab(t)
	c := l.propose("prod", policy.RiskWrite, "reason")
	for _, args := range [][]string{{c.ID}, {"reject", c.ID}, {"watch"}} {
		a, _, _ := l.app("y\n")
		a.Interactive = false
		r := l.run(a, args...)
		if r.code != 1 || !strings.Contains(r.stderr, "needs a terminal") {
			t.Errorf("%v non-interactive: exit %d, stderr %q", args, r.code, r.stderr)
		}
	}
	// -y used to approve without a terminal; it now explains why it's gone.
	a, _, _ := l.app("")
	a.Interactive = false
	if r := l.run(a, c.ID, "-y"); r.code != 2 || !strings.Contains(r.stderr, "-y was removed") {
		t.Errorf("-y: exit %d, stderr %q", r.code, r.stderr)
	}
	if got := l.get(c.ID); got.Status != changes.StatusPending {
		t.Fatalf("status = %s", got.Status)
	}
}

func TestFindAgent(t *testing.T) {
	procs := map[int]struct {
		p    proc
		ppid int
	}{
		100: {proc{pid: 100, comm: "devops-approve"}, 90},
		90:  {proc{pid: 90, comm: "bash", argv: []string{"/bin/bash", "-c", "devops-approve x"}}, 80},
		80:  {proc{pid: 80, comm: "node", argv: []string{"node", "--no-warnings", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}}, 1},
		70:  {proc{pid: 70, comm: "zsh", argv: []string{"-zsh"}}, 60},
		60:  {proc{pid: 60, comm: "Terminal", argv: []string{"/System/Applications/Utilities/Terminal.app/Contents/MacOS/Terminal"}}, 1},
		50:  {proc{pid: 50, comm: "bash"}, 40},
		40:  {proc{pid: 40, comm: "claude"}, 1},
		30:  {proc{pid: 30, comm: "python3", argv: []string{"python3", "/opt/aider/bin/aider", "--yes"}}, 1},
		20:  {proc{pid: 20, comm: "node", argv: []string{"node", "server.js", "claude"}}, 1},
	}
	read := func(pid int) (proc, int, bool) {
		e, ok := procs[pid]
		return e.p, e.ppid, ok
	}
	for _, c := range []struct {
		start int
		name  string
		found bool
	}{
		{100, "claude", true}, // node running Claude Code's cli.js
		{70, "", false},       // a person's terminal
		{50, "claude", true},  // the native claude binary
		{30, "aider", true},
		{20, "", false}, // "claude" as an argument of another script
		{999, "", false},
	} {
		name, _, found := findAgent(c.start, read)
		if name != c.name || found != c.found {
			t.Errorf("from %d: got %q %v, want %q %v", c.start, name, found, c.name, c.found)
		}
	}
}

func TestDestructiveChangesNeedTheTargetName(t *testing.T) {
	l := newLab(t)
	// Destructive changes need approval even where autonomy is high.
	c := l.propose("dev", policy.RiskDestructive, "scale down the canary")
	if c.Status != changes.StatusPending {
		t.Fatalf("status = %s", c.Status)
	}

	a, _, _ := l.app("y\n")
	r := l.run(a, c.ID)
	if r.code != 0 || !strings.Contains(r.stdout, "Type the name of the target (web)") ||
		!strings.Contains(r.stdout, "The name did not match.") {
		t.Errorf("answering y: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	if got := l.get(c.ID); got.Status != changes.StatusPending {
		t.Fatalf("status = %s after answering y", got.Status)
	}

	a, _, _ = l.app("web\n")
	if r := l.run(a, c.ID); r.code != 0 || !strings.Contains(r.stdout, "Approved") {
		t.Errorf("typing the name: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	if got := l.get(c.ID); got.Status != changes.StatusApproved {
		t.Errorf("status = %s", got.Status)
	}
}

func TestReject(t *testing.T) {
	l := newLab(t)
	c := l.propose("prod", policy.RiskWrite, "reason")
	a, _, _ := l.app("y\n")
	// Flags may follow the change ID.
	r := l.run(a, "reject", c.ID, "-m", "not during the freeze")
	if r.code != 0 || !strings.Contains(r.stdout, "Rejected "+c.ID) {
		t.Fatalf("exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	got := l.get(c.ID)
	if got.Status != changes.StatusRejected || got.Rejection.By != "alice@laptop" || got.Rejection.Note != "not during the freeze" {
		t.Errorf("rejection = %s %+v", got.Status, got.Rejection)
	}
	if e := l.auditEntries(); len(e) != 1 || e[0]["args"].(map[string]any)["action"] != "reject" {
		t.Errorf("audit = %v", e)
	}

	a, _, _ = l.app("y\n")
	if r := l.run(a, c.ID); r.code != 1 || !strings.Contains(r.stderr, "is rejected; there is nothing to approve") {
		t.Errorf("approving a rejected change: exit %d, stderr %q", r.code, r.stderr)
	}
}

func TestStatusChecks(t *testing.T) {
	l := newLab(t)

	// A human-approved change can't be approved again.
	c := l.propose("prod", policy.RiskWrite, "reason")
	if _, err := l.svc.Approve(c.ID, changes.Reviewer{By: "bob@desk"}); err != nil {
		t.Fatal(err)
	}
	a, _, _ := l.app("y\n")
	if r := l.run(a, c.ID); r.code != 1 || !strings.Contains(r.stderr, "already approved by bob@desk") {
		t.Errorf("re-approve: exit %d, stderr %q", r.code, r.stderr)
	}

	// An automatic approval can be confirmed by a person.
	auto := l.propose("dev", policy.RiskWrite, "reason")
	if !auto.AutoApproved() {
		t.Fatalf("dev write should be auto-approved: %+v", auto.Approval)
	}
	a, _, _ = l.app("y\n")
	if r := l.run(a, auto.ID); r.code != 0 {
		t.Errorf("confirming an auto-approval: exit %d, stderr %q", r.code, r.stderr)
	}
	if got := l.get(auto.ID); got.AutoApproved() || got.ApprovedBy() != "alice@laptop" {
		t.Errorf("approval = %+v", got.Approval)
	}

	// Expired changes can't be approved.
	old := l.propose("prod", policy.RiskWrite, "reason")
	a, _, _ = l.app("y\n")
	a.Now = func() time.Time { return old.ExpiresAt.Add(time.Second) }
	if r := l.run(a, old.ID); r.code != 1 || !strings.Contains(r.stderr, "is expired") || !strings.Contains(r.stdout, "EXPIRED") {
		t.Errorf("expired: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

func TestPrefixAndUnknownIDs(t *testing.T) {
	l := newLab(t)
	c := l.propose("prod", policy.RiskWrite, "reason")

	a, _, _ := l.app("")
	if r := l.run(a, "show", strings.TrimPrefix(c.ID, "chg_")[:5]); r.code != 0 || !strings.Contains(r.stdout, c.ID) {
		t.Errorf("show by prefix: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	a, _, _ = l.app("")
	if r := l.run(a, "show", "chg_zzzzzzzz"); r.code != 1 || !strings.Contains(r.stderr, "not found") {
		t.Errorf("unknown ID: exit %d, stderr %q", r.code, r.stderr)
	}
	a, _, _ = l.app("")
	if r := l.run(a, "show", "../../etc/passwd"); r.code != 1 {
		t.Errorf("path as ID: exit %d", r.code)
	}
}

func TestList(t *testing.T) {
	l := newLab(t)
	a, _, _ := l.app("")
	if r := l.run(a, "list"); r.code != 0 || !strings.Contains(r.stdout, "No changes are waiting for approval or apply in "+l.cfg.ChangesDir()) {
		t.Errorf("empty list: exit %d\n%s", r.code, r.stdout)
	}

	pending := l.propose("prod", policy.RiskWrite, "reason")
	auto := l.propose("dev", policy.RiskWrite, "reason")
	rejected := l.propose("prod", policy.RiskWrite, "reason")
	if _, err := l.svc.Reject(rejected.ID, changes.Reviewer{By: "bob"}); err != nil {
		t.Fatal(err)
	}

	a, _, _ = l.app("")
	r := l.run(a) // bare devops-approve lists
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	for _, want := range []string{"ID", "STATUS", pending.ID, "pending", auto.ID, "approved", "Review one with: devops-approve " + pending.ID} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("list lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, rejected.ID) {
		t.Errorf("closed change listed without -all:\n%s", r.stdout)
	}

	a, _, _ = l.app("")
	if r := l.run(a, "list", "-all", "-env", "prod"); !strings.Contains(r.stdout, rejected.ID) || strings.Contains(r.stdout, auto.ID) {
		t.Errorf("list -all -env prod:\n%s", r.stdout)
	}
	a, _, _ = l.app("")
	if r := l.run(a, "list", "-env", "nope"); r.code != 1 || !strings.Contains(r.stderr, "nope") {
		t.Errorf("unknown env: exit %d, stderr %q", r.code, r.stderr)
	}
}

func TestUntrustedTextCannotControlTheTerminal(t *testing.T) {
	l := newLab(t)
	reason := "routine scale-up\x1b[2J\x1b[1A\x1b]0;owned\x07 looks safe \u202eevil\u202c\r\nfake: approved"
	c := l.propose("prod", policy.RiskWrite, reason)

	a, _, _ := l.app("")
	r := l.run(a, "show", c.ID)
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if strings.ContainsAny(r.stdout, "\x1b\x07\r\u202e\u202c") {
		t.Errorf("raw control characters reached the terminal: %q", r.stdout)
	}
	for _, want := range []string{`\x1b[2J`, `\x1b]0;owned\x07`, `<U+202E>evil<U+202C>`, `\x0d`} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks the visible escape %q:\n%s", want, r.stdout)
		}
	}
}

func TestSafe(t *testing.T) {
	for in, want := range map[string]string{
		"plain text":        "plain text",
		"tab\tand\nnewline": "tab\tand\nnewline",
		"\x1b[31mred":       `\x1b[31mred`,
		"bell\x07":          `bell\x07`,
		"del\x7f":           `del\x7f`,
		"c1\u009b31m":       `c1\x9b31m`,
		"rtl\u202eoverride": "rtl<U+202E>override",
		"isolate\u2066x":    "isolate<U+2066>x",
		"zero\u200bwidth":   "zero<U+200B>width",
		"bom\ufeff":         "bom<U+FEFF>",
		"unicode café ✓ 日本": "unicode café ✓ 日本",
	} {
		if got := safe(in); got != want {
			t.Errorf("safe(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestColorOnlyWhenEnabled(t *testing.T) {
	l := newLab(t)
	c := l.propose("prod", policy.RiskWrite, "reason")
	a, _, _ := l.app("")
	a.Color = true
	r := l.run(a, "show", c.ID)
	if !strings.Contains(r.stdout, "\x1b[1;33mPENDING\x1b[0m") || !strings.Contains(r.stdout, "\x1b[32m+replicas: 4\x1b[0m") {
		t.Errorf("colors missing:\n%q", r.stdout)
	}
}

func TestUsageErrors(t *testing.T) {
	l := newLab(t)
	for _, args := range [][]string{{"show"}, {"show", "a", "b"}, {"list", "-bogus"}, {"reject"}} {
		a, _, _ := l.app("")
		if r := l.run(a, args...); r.code != 2 || !strings.Contains(r.stderr, "Usage:") {
			t.Errorf("%v: exit %d, stderr %q", args, r.code, r.stderr)
		}
	}
	a, _, _ := l.app("")
	if r := l.run(a, "help"); r.code != 0 || !strings.Contains(r.stdout, "devops-approve watch") {
		t.Errorf("help: exit %d\n%s", r.code, r.stdout)
	}
	a, _, _ = l.app("")
	if r := l.run(a, "version"); r.code != 0 || strings.TrimSpace(r.stdout) != "test" {
		t.Errorf("version: %q", r.stdout)
	}
	a, _, _ = l.app("")
	if code := a.Run(context.Background(), []string{"list", "-config", filepath.Join(t.TempDir(), "missing.yaml")}); code != 1 {
		t.Errorf("missing config: exit %d", code)
	}
}

// syncBuffer is a bytes.Buffer safe to read while watch writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestWatchPromptsForNewChanges(t *testing.T) {
	l := newLab(t)
	first := l.propose("prod", policy.RiskWrite, "first")
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinW.Close()
	out := &syncBuffer{}
	a := &App{
		Stdin: stdinR, Stdout: out, Stderr: out, Getenv: func(string) string { return "" },
		Interactive: true, User: "alice@laptop", PollInterval: 10 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- a.Run(ctx, []string{"watch", "-config", l.cfgPath}) }()

	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; output:\n%s", what, out.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor("the first prompt", func() bool { return strings.Contains(out.String(), "[a]pprove, [r]eject or [s]kip?") })
	if _, err := stdinW.WriteString("a\n"); err != nil {
		t.Fatal(err)
	}
	waitFor("the approval", func() bool { return l.get(first.ID).Status == changes.StatusApproved })

	second := l.propose("prod", policy.RiskWrite, "second")
	waitFor("the second prompt", func() bool { return strings.Contains(out.String(), second.ID) })
	if _, err := stdinW.WriteString("r\n"); err != nil {
		t.Fatal(err)
	}
	waitFor("the rejection", func() bool { return l.get(second.ID).Status == changes.StatusRejected })

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("watch exit %d:\n%s", code, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("watch did not stop when cancelled")
	}
	if strings.Count(out.String(), first.ID+"  ") != 1 {
		t.Errorf("the first change was shown more than once:\n%s", out.String())
	}
}

func TestRelative(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{
		-30 * time.Second: "30s ago",
		12 * time.Minute:  "in 12m",
		-3 * time.Hour:    "3h ago",
		72 * time.Hour:    "in 3d",
	} {
		if got := relative(now.Add(d), now); got != want {
			t.Errorf("relative(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestTamperedRecordsAreShownSafely(t *testing.T) {
	l := newLab(t)
	c := l.propose("prod", policy.RiskWrite, "reason")
	// Someone edits the stored record: the status is not part of the
	// proposal digest, so it must be checked and escaped on its own.
	path := filepath.Join(l.cfg.ChangesDir(), c.ID+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	rec["status"] = "approved\x1b]0;owned\x07\x1b[2J"
	raw, _ = json.Marshal(rec)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"list", "-all"}, {"show", c.ID}, {c.ID}} {
		a, _, _ := l.app("y\n")
		r := l.run(a, args...)
		if strings.ContainsAny(r.stdout+r.stderr, "\x1b\x07") {
			t.Errorf("%v: raw control characters reached the terminal: %q", args, r.stdout+r.stderr)
		}
		if args[0] == c.ID && (r.code != 1 || !strings.Contains(r.stderr, "failed its integrity check")) {
			t.Errorf("approving a tampered record: exit %d, stderr %q", r.code, r.stderr)
		}
	}
	if got := l.get(c.ID); got.EffectiveStatus(time.Now()) != changes.StatusInvalid {
		t.Errorf("tampered record: status %s", got.EffectiveStatus(time.Now()))
	}
}

func TestReadOnlyCommandsWriteNothing(t *testing.T) {
	l := newLab(t)
	c := l.propose("prod", policy.RiskWrite, "reason")
	for _, args := range [][]string{{"list"}, {"show", c.ID}} {
		a, _, _ := l.app("")
		if r := l.run(a, args...); r.code != 0 {
			t.Fatalf("%v: exit %d %s", args, r.code, r.stderr)
		}
	}
	if _, err := os.Stat(l.cfg.AuditPath()); !os.IsNotExist(err) {
		t.Errorf("list/show created the audit log: %v", err)
	}
}
