package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadsRepoConfig(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.EnvNames(), ","); got != "dev,prod,staging" {
		t.Errorf("envs = %s", got)
	}
	if cfg.Environments["dev"].K8sContext != "kind-dev" || cfg.Environments["prod"].Autonomy != AutonomyLow {
		t.Errorf("environments = %+v", cfg.Environments)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	if cfg.Root != root {
		t.Errorf("root = %s, want %s", cfg.Root, root)
	}
	if cfg.AuditPath() != filepath.Join(root, "audit", "audit.jsonl") {
		t.Errorf("audit path = %s", cfg.AuditPath())
	}
	if !cfg.Modules.K8s || cfg.Limits.CommandTimeout() != 120*time.Second {
		t.Errorf("modules=%+v limits=%+v", cfg.Modules, cfg.Limits)
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := Parse([]byte("environments:\n  dev: {k8s_context: kind-dev}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Environments["dev"].Autonomy != AutonomyLow {
		t.Errorf("autonomy should default to the safest level, got %q", cfg.Environments["dev"].Autonomy)
	}
	want := Limits{MaxOutputChars: 20000, CommandTimeoutSec: 120, MaxLogLines: 500, MaxEvents: 50}
	if cfg.Limits != want || !cfg.Modules.K8s || cfg.Audit.Path != "audit/audit.jsonl" {
		t.Errorf("defaults: %+v %+v %+v", cfg.Limits, cfg.Modules, cfg.Audit)
	}
}

func TestRejectsInvalidConfig(t *testing.T) {
	cases := map[string]struct{ yaml, wantErr string }{
		"unknown key (typo)": {"environments:\n  dev: {k8s_contxt: x}\n", "k8s_contxt"},
		"unknown top level":  {"environments: {dev: {}}\npolicy: {}\n", "policy"},
		"no environments":    {"limits: {max_log_lines: 10}\n", "at least one environment"},
		"empty file":         {"", "at least one environment"},
		"bad autonomy":       {"environments:\n  dev: {autonomy: yolo}\n", "autonomy"},
		"bad env name":       {"environments:\n  Dev_1: {}\n", "invalid name"},
		"zero limit":         {"environments: {dev: {}}\nlimits: {max_output_chars: 0}\n", "max_output_chars"},
		"negative timeout":   {"environments: {dev: {}}\nlimits: {command_timeout_sec: -1}\n", "command_timeout_sec"},
		"empty audit path":   {"environments: {dev: {}}\naudit: {path: ''}\n", "audit.path"},
		"malformed yaml":     {"environments: [\n", "invalid YAML"},
		"wrong type":         {"environments: {dev: {terraform_dirs: 5}}\n", "invalid YAML"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want it to mention %q", err, tc.wantErr)
			}
		})
	}
}

func TestEnvLookup(t *testing.T) {
	cfg, err := Parse([]byte("environments:\n  prod: {}\n  dev: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Env("dev"); err != nil {
		t.Error(err)
	}
	if _, err := cfg.Env("qa"); err == nil || !strings.Contains(err.Error(), "valid envs: dev, prod") {
		t.Errorf("err = %v", err)
	}
}

func TestLoadFromEnvVarAndRootResolution(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "harness.yaml")
	if err := os.WriteFile(path, []byte("environments: {dev: {kubeconfig: kube/dev.yaml}}\naudit: {path: logs/a.jsonl}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvVar, path)
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Root != dir {
		t.Errorf("root = %s, want the file's directory %s", cfg.Root, dir)
	}
	if cfg.AuditPath() != filepath.Join(dir, "logs", "a.jsonl") {
		t.Errorf("audit path = %s", cfg.AuditPath())
	}
	if got := cfg.Resolve(cfg.Environments["dev"].Kubeconfig); got != filepath.Join(dir, "kube", "dev.yaml") {
		t.Errorf("kubeconfig = %s", got)
	}
	if got := cfg.Resolve("/abs/path"); got != "/abs/path" {
		t.Errorf("absolute paths must be kept: %s", got)
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Error("expected an error for a missing file")
	}
}
