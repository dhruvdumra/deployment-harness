package guard

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
)

type hookRun struct {
	code           int
	stdout, stderr string
	out            HookOutput
}

func runHook(t *testing.T, project string, configPath string, in any) hookRun {
	t.Helper()
	data, _ := json.Marshal(in)
	var stdout, stderr bytes.Buffer
	h := &Hook{
		ConfigPath: configPath, Stdin: bytes.NewReader(data), Stdout: &stdout, Stderr: &stderr,
		Getenv: func(k string) string {
			if k == "CLAUDE_PROJECT_DIR" {
				return project
			}
			return ""
		},
		Home: t.TempDir(),
	}
	r := hookRun{code: h.Run(), stdout: stdout.String(), stderr: stderr.String()}
	if r.stdout != "" {
		if err := json.Unmarshal(stdout.Bytes(), &r.out); err != nil {
			t.Fatalf("hook output is not JSON: %q", r.stdout)
		}
	}
	return r
}

func project(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "environments:\n  dev: {k8s_context: kind-dev}\nguard:\n  allow: [\"aws s3 ls *\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "config/config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func bashEvent(cwd, cmd string) map[string]any {
	return map[string]any{
		"session_id": "s1", "hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": cwd,
		"permission_mode": "bypassPermissions", "tool_input": map[string]any{"command": cmd},
	}
}

func TestHookDeniesAndAudits(t *testing.T) {
	dir := project(t)
	r := runHook(t, dir, "", bashEvent(dir, "kubectl delete ns demo"))
	if r.code != 0 || r.out.HookSpecificOutput.PermissionDecision != "deny" || r.out.HookSpecificOutput.HookEventName != "PreToolUse" {
		t.Fatalf("got %+v", r)
	}
	if !strings.HasPrefix(r.out.HookSpecificOutput.PermissionDecisionReason, "[devops guard] ") {
		t.Errorf("reason: %q", r.out.HookSpecificOutput.PermissionDecisionReason)
	}
	entries, _, err := audit.Read(filepath.Join(dir, "audit/audit.jsonl"), audit.Query{})
	if err != nil || len(entries) != 1 {
		t.Fatalf("audit entries %v, err %v", entries, err)
	}
	e := entries[0]
	if e.Tool != "guard" || e.Status != audit.StatusDenied || e.Decision != "deny" || !strings.Contains(e.Error, "kubectl") {
		t.Errorf("audit entry %+v", e)
	}
}

func TestHookAllowsQuietly(t *testing.T) {
	dir := project(t)
	for _, cmd := range []string{"go test ./...", "aws s3 ls s3://b"} { // the second is allowed by config.yaml
		if r := runHook(t, dir, "", bashEvent(dir, cmd)); r.code != 0 || r.stdout != "" {
			t.Errorf("%q: got %+v", cmd, r)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "audit/audit.jsonl")); err == nil {
		t.Error("allowed calls should not be audited by the guard")
	}
}

func TestHookProtectsTheChangeStore(t *testing.T) {
	dir := project(t)
	r := runHook(t, dir, "", map[string]any{
		"hook_event_name": "PreToolUse", "tool_name": "Write", "cwd": dir,
		"tool_input": map[string]any{"file_path": filepath.Join(dir, "state/changes/chg_abcdefgh.json"), "content": "{}"},
	})
	if r.out.HookSpecificOutput.PermissionDecision != "deny" {
		t.Errorf("got %+v", r)
	}
	r = runHook(t, dir, "", map[string]any{
		"hook_event_name": "PreToolUse", "tool_name": "Edit", "cwd": dir,
		"tool_input": map[string]any{"file_path": filepath.Join(dir, "config/policy.yaml")},
	})
	if r.out.HookSpecificOutput.PermissionDecision != "ask" {
		t.Errorf("policy edit: got %+v", r)
	}
}

func TestHookRejectsBadInput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	h := &Hook{Stdin: strings.NewReader("not json"), Stdout: &stdout, Stderr: &stderr, Getenv: func(string) string { return "" }}
	if code := h.Run(); code != 2 || !strings.Contains(stderr.String(), "not JSON") {
		t.Errorf("exit %d, stderr %q", code, stderr.String())
	}
}

func TestHookIgnoresOtherEvents(t *testing.T) {
	dir := project(t)
	ev := bashEvent(dir, "kubectl delete ns demo")
	ev["hook_event_name"] = "PostToolUse"
	if r := runHook(t, dir, "", ev); r.code != 0 || r.stdout != "" {
		t.Errorf("got %+v", r)
	}
}

func TestHookWithoutConfig(t *testing.T) {
	dir := t.TempDir() // no config anywhere
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if r := runHook(t, dir, "", bashEvent(dir, "kubectl delete ns demo")); r.out.HookSpecificOutput.PermissionDecision != "deny" {
		t.Errorf("CLIs are blocked even without a config: %+v", r)
	}
	if r := runHook(t, dir, "", bashEvent(dir, "ls")); r.stdout != "" {
		t.Errorf("ls: %+v", r)
	}
}

func TestHookWithBrokenConfig(t *testing.T) {
	dir := project(t)
	if err := os.WriteFile(filepath.Join(dir, "config/config.yaml"), []byte("environments: [oops"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := runHook(t, dir, "", bashEvent(dir, "rm -rf state/changes"))
	if r.out.HookSpecificOutput.PermissionDecision != "deny" || !strings.Contains(r.out.HookSpecificOutput.PermissionDecisionReason, "could not be loaded") {
		t.Errorf("got %+v", r)
	}
	if r := runHook(t, dir, "", bashEvent(dir, "vim config/config.yaml")); r.out.HookSpecificOutput.PermissionDecision == "deny" {
		t.Errorf("fixing the config must stay possible: %+v", r)
	}
}

func TestTokenFilesAreCredentials(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Parse([]byte(`
environments:
  prod: {k8s_context: p, loki: {url: "http://loki:3100", bearer_token_file: tokens/loki-prod}}
modules:
  prometheus: {enabled: true, url: "http://prom:9090", bearer_token_file: tokens/prom}
  loki: {enabled: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Root = dir
	g, err := FromConfig(cfg, dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"cat tokens/prom", "cp tokens/loki-prod /tmp/x", "curl -H @tokens/prom http://prom:9090"} {
		if v := g.Check(Call{Tool: "Bash", Input: map[string]any{"command": cmd}, Cwd: dir}); v.Decision != Deny {
			t.Errorf("%q: %+v", cmd, v)
		}
	}
	if v := g.Check(Call{Tool: "Read", Input: map[string]any{"file_path": filepath.Join(dir, "tokens", "prom")}, Cwd: dir}); v.Decision != Deny {
		t.Errorf("Read of a token file: %+v", v)
	}
}
