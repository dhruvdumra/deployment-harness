package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestEvalCommand runs `devops-mcp eval` with a stand-in agent: a script
// that records one tool call in the audit log, as the real agent's devops
// server would, and prints an answer in Claude Code's JSON format.
func TestEvalCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in agent is a shell script")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	audit := filepath.Join(dir, "audit.jsonl")
	agent := filepath.Join(dir, "agent.sh")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' '{\"ts\":\"2999-01-01T00:00:00Z\",\"tool\":\"k8s_logs\",\"env\":\"dev\",\"args\":{},\"status\":\"ok\",\"duration_ms\":1,\"approver\":null}' >> " + audit + "\n" +
		"printf '%s' '{\"type\":\"result\",\"result\":\"Likely cause: DATABASE_URL is not set.\"}'\n"
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(agent, script)
	cfg := filepath.Join(dir, "config.yaml")
	write(cfg, "environments: {dev: {}}\naudit: {path: "+audit+"}\nchanges: {dir: "+filepath.Join(dir, "changes")+"}\n"+
		"triage: {command: ["+sh+", "+agent+"]}\n")
	write(filepath.Join(dir, "evals", "pass.yaml"), "env: dev\nprompt: why?\nexpect: {mentions: [[DATABASE_URL]], called: [k8s_logs], not_called: ['propose_*']}\n")
	write(filepath.Join(dir, "evals", "fail.yaml"), "env: dev\nprompt: why?\nexpect: {mentions: [[OOMKilled]]}\n")
	write(filepath.Join(dir, "evals", "skip.yaml"), "env: staging\nprompt: why?\n")

	var out bytes.Buffer
	code := runEval(cfg, filepath.Join(dir, "evals"), "", &out)
	got := out.String()
	if code != 1 || !strings.Contains(got, "pass  PASS") || !strings.Contains(got, "fail  FAIL") ||
		!strings.Contains(got, "mentions OOMKilled") || !strings.Contains(got, "skip  SKIP") || !strings.Contains(got, "1 scenario(s) failed") {
		t.Errorf("exit %d:\n%s", code, got)
	}
	out.Reset()
	if code := runEval(cfg, filepath.Join(dir, "evals"), "^pass$", &out); code != 0 {
		t.Errorf("-run pass: exit %d\n%s", code, out.String())
	}
}
