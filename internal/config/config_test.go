package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoadsRepoConfig(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// Exactly the lab's clusters, so `make check` passes after `make lab-up`.
	if got := strings.Join(cfg.EnvNames(), ","); got != "dev,prod" {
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
	if !cfg.Modules.K8s || cfg.Limits.CommandTimeout() != 120*time.Second || cfg.Limits.MaxReplicas != 50 {
		t.Errorf("modules=%+v limits=%+v", cfg.Modules, cfg.Limits)
	}
	if cfg.ChangesDir() != filepath.Join(root, "state", "changes") {
		t.Errorf("changes dir = %s", cfg.ChangesDir())
	}
	if p, required := cfg.PolicyPath(); p != filepath.Join(root, "config", "policy.yaml") || required {
		t.Errorf("policy path = %s (required %v)", p, required)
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
	want := Limits{MaxOutputChars: 20000, CommandTimeoutSec: 120, MaxLogLines: 500, MaxEvents: 50, MaxReplicas: 50, MaxSeries: 50, MaxPoints: 60}
	if cfg.Limits != want || !cfg.Modules.K8s || cfg.Audit.Path != "audit/audit.jsonl" || cfg.Changes.Dir != "state/changes" {
		t.Errorf("defaults: %+v %+v %+v %+v", cfg.Limits, cfg.Modules, cfg.Audit, cfg.Changes)
	}
	if path, required := cfg.PolicyPath(); path != "" || required {
		t.Errorf("a parsed config has no file, so the built-in policy applies; got %q %v", path, required)
	}
}

func TestWriteContextDefaultsToReadContext(t *testing.T) {
	cfg, err := Parse([]byte(`
environments:
  dev:  {k8s_context: kind-dev}
  prod: {k8s_context: prod-readonly, k8s_write_context: prod-deployer}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Environments["dev"].WriteContext(); got != "kind-dev" {
		t.Errorf("dev write context = %q", got)
	}
	if got := cfg.Environments["prod"].WriteContext(); got != "prod-deployer" {
		t.Errorf("prod write context = %q", got)
	}
}

func TestPolicyAndChangesPaths(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfgDir, "config.yaml")
	write := func(body string) *Config {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := write("environments: {dev: {}}\n")
	if p, required := cfg.PolicyPath(); p != filepath.Join(cfgDir, "policy.yaml") || required {
		t.Errorf("default policy path = %q required=%v", p, required)
	}
	if got := cfg.ChangesDir(); got != filepath.Join(dir, "state", "changes") {
		t.Errorf("changes dir = %s", got)
	}
	abs := filepath.Join(t.TempDir(), "changes") // absolute on every OS
	cfg = write("environments: {dev: {}}\npolicy_file: policies/strict.yaml\nchanges: {dir: '" + abs + "'}\n")
	if p, required := cfg.PolicyPath(); p != filepath.Join(dir, "policies", "strict.yaml") || !required {
		t.Errorf("explicit policy path = %q required=%v", p, required)
	}
	if got := cfg.ChangesDir(); got != abs {
		t.Errorf("changes dir = %s", got)
	}
}

func TestLoadFallsBackToUserConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv(EnvVar, "")
	t.Chdir(t.TempDir()) // no config/config.yaml here
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "pass -config") {
		t.Fatalf("missing config should explain where it looked: %v", err)
	}
	user := UserPath()
	if err := os.MkdirAll(filepath.Dir(user), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(user, []byte("environments: {dev: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Path != user || cfg.Root != filepath.Dir(user) {
		t.Errorf("path=%s root=%s", cfg.Path, cfg.Root)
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
		"empty changes dir":  {"environments: {dev: {}}\nchanges: {dir: ''}\n", "changes.dir"},
		"zero max replicas":  {"environments: {dev: {}}\nlimits: {max_replicas: 0}\n", "max_replicas"},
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
	if abs := filepath.Join(t.TempDir(), "abs"); cfg.Resolve(abs) != abs {
		t.Errorf("absolute paths must be kept: %s", cfg.Resolve(abs))
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Error("expected an error for a missing file")
	}
}

func TestDefaultPathSkipsSomeoneElsesConfig(t *testing.T) {
	project, xdg := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv(EnvVar, "")
	t.Chdir(project)
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// An application's own config/config.yaml...
	write(filepath.Join(project, "config/config.yaml"), "database:\n  host: localhost\n")
	// ...and the user's devops config.
	user := filepath.Join(xdg, "devops-mcp/config.yaml")
	write(user, "environments:\n  dev: {k8s_context: kind-dev}\n")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Path != user {
		t.Errorf("loaded %s, want the user config %s", cfg.Path, user)
	}
	// A devops config in the project still wins.
	write(filepath.Join(project, "config/config.yaml"), "environments:\n  prod: {k8s_context: p}\n")
	if cfg, err = Load(""); err != nil || cfg.Path == user {
		t.Errorf("project config not preferred: %v %v", cfg, err)
	}
}

func TestGuardConfigValidation(t *testing.T) {
	for _, bad := range []string{
		`guard: {allow: ["devops-approve *"]}`,
		`guard: {allow: [""]}`,
		`guard: {block: ["rm -rf"]}`,
		`guard: {allow: ["$(x) y"]}`,
	} {
		if _, err := Parse([]byte("environments: {dev: {k8s_context: x}}\n" + bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
	if _, err := Parse([]byte("environments: {dev: {k8s_context: x}}\nguard: {allow: [\"aws s3 ls *\"], block: [mycorp-deploy]}")); err != nil {
		t.Error(err)
	}
}

func TestEndpoints(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "harness.yaml")
	body := `
environments:
  dev: {k8s_context: d}
  prod:
    k8s_context: p
    prometheus: {url: "https://prom.prod.example.com", bearer_token_file: tokens/prom-prod}
    loki: {tenant: prod}
  staging:
    k8s_context: s
    loki: {url: "http://loki.staging:3100"}
modules:
  prometheus: {enabled: true, url: "http://prometheus:9090", bearer_token_file: tokens/prom}
  loki: {enabled: true, url: "http://loki:3100", bearer_token_file: tokens/loki, tenant: shared}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	tok := func(name string) string { return filepath.Join(dir, "tokens", name) }
	cases := []struct {
		got, want *Endpoint
	}{
		// The module's endpoint, with its token and tenant.
		{cfg.PrometheusEndpoint("dev"), &Endpoint{URL: "http://prometheus:9090", BearerTokenFile: tok("prom")}},
		{cfg.LokiEndpoint("dev"), &Endpoint{URL: "http://loki:3100", BearerTokenFile: tok("loki"), Tenant: "shared"}},
		// Its own server: the module's token doesn't follow.
		{cfg.PrometheusEndpoint("prod"), &Endpoint{URL: "https://prom.prod.example.com", BearerTokenFile: tok("prom-prod")}},
		{cfg.LokiEndpoint("staging"), &Endpoint{URL: "http://loki.staging:3100"}},
		// Only a tenant: the module's server and token, its own tenant.
		{cfg.LokiEndpoint("prod"), &Endpoint{URL: "http://loki:3100", BearerTokenFile: tok("loki"), Tenant: "prod"}},
	}
	for i, c := range cases {
		if c.got == nil || *c.got != *c.want {
			t.Errorf("case %d: got %+v, want %+v", i, c.got, c.want)
		}
	}
	creds := cfg.CredentialFiles()
	for _, want := range []string{tok("prom"), tok("loki"), tok("prom-prod")} {
		if !slices.Contains(creds, want) {
			t.Errorf("credential files %v lack %s", creds, want)
		}
	}

	off, err := Parse([]byte("environments:\n  dev: {prometheus: {url: 'http://p:9090'}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if off.PrometheusEndpoint("dev") != nil {
		t.Error("an endpoint must not be used while its module is off")
	}
}

func TestRejectsBadEndpoints(t *testing.T) {
	for _, bad := range []string{
		"modules: {prometheus: {enabled: true, url: 'ftp://p'}}",
		"modules: {prometheus: {enabled: true, url: 'http://user:pass@p:9090'}}",
		"modules: {loki: {enabled: true, url: 'http://l:3100?x=1'}}",
		"modules: {loki: {enabled: true, url: '/loki'}}",
		"modules: {loki: {enabled: true, url: 'http://l', tenant: 'a b'}}",
		"limits: {max_series: 0}",
		"limits: {max_points: 1}",
		"runbooks: {dirs: ['']}",
	} {
		if _, err := Parse([]byte("environments: {dev: {}}\n" + bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
	if _, err := Parse([]byte("environments:\n  dev: {loki: {url: 'http://u:p@l'}}\n")); err == nil ||
		!strings.Contains(err.Error(), "bearer_token_file") {
		t.Errorf("credentials in an env's URL: %v", err)
	}
}

func TestGitHubAndAWSConfig(t *testing.T) {
	cfg, err := Parse([]byte(`
environments:
  dev:  {aws_profile: dev-ro, aws_region: eu-west-1}
  prod: {github_repos: [acme/infra, acme/app]}
modules: {github: {enabled: true, repo: acme/app, bearer_token_file: /tokens/gh}}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.GitHubRepos("dev"); !slices.Equal(got, []string{"acme/app"}) {
		t.Errorf("dev repos %v (the module's repo is the default)", got)
	}
	if got := cfg.GitHubRepos("prod"); len(got) != 2 {
		t.Errorf("prod repos %v", got)
	}
	if ep := cfg.GitHubEndpoint(); ep.URL != "https://api.github.com" || !slices.Contains(cfg.CredentialFiles(), ep.BearerTokenFile) {
		t.Errorf("endpoint %+v, credential files %v", ep, cfg.CredentialFiles())
	}
	cfg.Modules.GitHub.Enabled = false
	if cfg.GitHubRepos("prod") != nil {
		t.Error("repos with the module off")
	}
	for _, bad := range []string{
		"environments: {dev: {github_repos: [not-a-repo]}}",
		"environments: {dev: {github_repos: [a/b/c]}}",
		"environments: {dev: {aws_region: moon-1}}",
		"environments: {dev: {aws_profile: --debug}}",
		"environments: {dev: {}}\nmodules: {github: {repo: 'x y/z'}}",
		"environments: {dev: {}}\nmodules: {github: {url: 'http://u:p@ghe'}}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}

func TestTriageBotAndGCPConfig(t *testing.T) {
	cfg, err := Parse([]byte("environments: {prod: {gcp_project: shop-prod-123, gcp_configuration: prod-ro}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Triage.Command[0] != "claude" || cfg.Triage.Timeout() != 600*time.Second || cfg.Bot.Listen != "127.0.0.1:8090" ||
		cfg.Bot.EnvLabel != "env" || cfg.Bot.Cooldown() != 30*time.Minute {
		t.Errorf("defaults %+v %+v", cfg.Triage, cfg.Bot)
	}
	for _, bad := range []string{
		"environments: {dev: {gcp_project: Bad_Project}}",
		"environments: {dev: {gcp_configuration: '--x'}}",
		"environments: {dev: {}}\ntriage: {command: []}",
		"environments: {dev: {}}\nbot: {env_label: 'a b'}",
		"environments: {dev: {}}\nbot: {cooldown_sec: -1}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}
