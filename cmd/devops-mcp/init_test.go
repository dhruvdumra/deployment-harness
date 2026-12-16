package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/scaffold"
)

// testEnv is a machine with a few kubectl contexts and no devops config yet.
func testEnv(t *testing.T, contexts ...string) initEnv {
	t.Helper()
	home := t.TempDir()
	return initEnv{
		executable: "/opt/bin/devops-mcp",
		home:       home,
		userConfig: filepath.Join(home, ".config", "devops-mcp", "config.yaml"),
		stateDir:   filepath.Join(home, ".local", "state", "devops-mcp"),
		contexts:   func() ([]string, error) { return contexts, nil },
		lookPath:   func(string) (string, error) { return "", errors.New("not found") },
		goos:       "darwin",
	}
}

// newProject is an empty git checkout.
func newProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// snapshot reads every file under the directories, keyed by path.
func snapshot(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, d := range dirs {
		err := filepath.WalkDir(d, func(p string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			files[p] = string(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func runInitTest(t *testing.T, o initOptions, env initEnv) string {
	t.Helper()
	var out bytes.Buffer
	if err := initProject(o, env, &out); err != nil {
		t.Fatalf("init: %v\n%s", err, out.String())
	}
	return out.String()
}

func TestInitFreshProject(t *testing.T) {
	project := newProject(t)
	env := testEnv(t, "kind-dev", "arn:aws:eks:eu-west-1:123456789012:cluster/prod-eu", "gke_shop_europe-west1_staging")
	out := runInitTest(t, initOptions{dir: project, sandbox: true}, env)

	for _, p := range []string{
		env.userConfig,
		filepath.Join(filepath.Dir(env.userConfig), "policy.yaml"),
		filepath.Join(project, ".mcp.json"),
		filepath.Join(project, ".claude", "settings.json"),
		filepath.Join(project, ".claude", "agents", "triager.md"),
		filepath.Join(project, ".claude", "skills", "deploy-rollback", "SKILL.md"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("not written: %v", err)
		}
	}
	// The change store and audit log live in the state dir, outside the
	// project, so there is nothing to ignore.
	if _, err := os.Stat(filepath.Join(project, ".gitignore")); err == nil {
		t.Error("wrote a .gitignore for paths outside the project")
	}

	cfg, err := config.Load(env.userConfig)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		ctx      string
		autonomy config.Autonomy
	}{
		"kind-dev":                      {"kind-dev", config.AutonomyHigh},
		"prod-eu":                       {"arn:aws:eks:eu-west-1:123456789012:cluster/prod-eu", config.AutonomyLow},
		"gke-shop-europe-west1-staging": {"gke_shop_europe-west1_staging", config.AutonomyLow},
	}
	if len(cfg.Environments) != len(want) {
		t.Errorf("environments = %v", cfg.EnvNames())
	}
	for name, w := range want {
		e, ok := cfg.Environments[name]
		if !ok || e.K8sContext != w.ctx || e.Autonomy != w.autonomy {
			t.Errorf("%s = %+v (found %v), want context %s autonomy %s", name, e, ok, w.ctx, w.autonomy)
		}
	}
	if cfg.ChangesDir() != filepath.Join(env.stateDir, "changes") || cfg.AuditPath() != filepath.Join(env.stateDir, "audit.jsonl") {
		t.Errorf("changes %s audit %s", cfg.ChangesDir(), cfg.AuditPath())
	}

	mcp := readFile(t, filepath.Join(project, ".mcp.json"))
	if !strings.Contains(mcp, `"command": "/opt/bin/devops-mcp"`) || !strings.Contains(mcp, jsonText(env.userConfig)) {
		t.Errorf(".mcp.json:\n%s", mcp)
	}
	settings := readFile(t, filepath.Join(project, ".claude", "settings.json"))
	for _, s := range []string{`"guard"`, `"onFailure": "block"`, `"mcp__devops__apply_change"`, `"enabled": true`} {
		if !strings.Contains(settings, s) {
			t.Errorf("settings.json lacks %s:\n%s", s, settings)
		}
	}
	triager := readFile(t, filepath.Join(project, ".claude", "agents", "triager.md"))
	var toolsLine string
	for _, l := range strings.Split(triager, "\n") {
		if strings.HasPrefix(l, "tools:") {
			toolsLine = l
		}
	}
	if !strings.Contains(toolsLine, "mcp__devops__k8s_logs") || strings.Contains(toolsLine, "propose_") || strings.Contains(toolsLine, "apply_change") {
		t.Errorf("the triager must get the read tools only: %s", toolsLine)
	}
	if !strings.Contains(out, "Wrote:") || !strings.Contains(out, "Next:") {
		t.Errorf("output:\n%s", out)
	}
}

func TestInitRerunChangesNothing(t *testing.T) {
	project := newProject(t)
	env := testEnv(t, "kind-dev")
	runInitTest(t, initOptions{dir: project, sandbox: true}, env)
	before := snapshot(t, project, env.home)
	out := runInitTest(t, initOptions{dir: project, sandbox: true}, env)
	if !strings.Contains(out, "already set up") {
		t.Errorf("second run:\n%s", out)
	}
	after := snapshot(t, project, env.home)
	if len(after) != len(before) {
		t.Errorf("files before %d, after %d", len(before), len(after))
	}
	for p, b := range before {
		if after[p] != b {
			t.Errorf("%s changed on the second run", p)
		}
	}
}

func TestInitDryRunWritesNothing(t *testing.T) {
	project := newProject(t)
	env := testEnv(t, "kind-dev")
	out := runInitTest(t, initOptions{dir: project, sandbox: true, dryRun: true}, env)
	if !strings.Contains(out, "Would write:") || strings.Contains(out, "Next:") {
		t.Errorf("output:\n%s", out)
	}
	if files := snapshot(t, project, env.home); len(files) != 0 {
		t.Errorf("dry run wrote %v", files)
	}
}

func TestInitMergesIntoExistingFiles(t *testing.T) {
	project := newProject(t)
	env := testEnv(t, "kind-dev")
	settingsPath := filepath.Join(project, ".claude", "settings.json")
	writeFile(t, settingsPath, `{
  "model": "opus",
  "permissions": {
    "allow": [
      "Bash(npm run build && npm test)"
    ]
  },
  "env": {
    "FOO": "<bar>"
  }
}
`)
	mcpPath := filepath.Join(project, ".mcp.json")
	writeFile(t, mcpPath, `{
  "mcpServers": {
    "github": {
      "command": "gh-mcp",
      "args": []
    }
  }
}
`)
	runInitTest(t, initOptions{dir: project, sandbox: true}, env)

	settings := readFile(t, settingsPath)
	for _, s := range []string{`"model": "opus"`, `"Bash(npm run build && npm test)"`, `"FOO": "<bar>"`, `"onFailure": "block"`} {
		if !strings.Contains(settings, s) {
			t.Errorf("settings.json lacks %s:\n%s", s, settings)
		}
	}
	if i, j := strings.Index(settings, `"model"`), strings.Index(settings, `"permissions"`); i < 0 || i > j {
		t.Errorf("key order changed:\n%s", settings)
	}
	if strings.Index(settings, "npm run build") > strings.Index(settings, "mcp__devops__") {
		t.Errorf("the user's rules should stay first:\n%s", settings)
	}
	mcp := readFile(t, mcpPath)
	if !strings.Contains(mcp, `"gh-mcp"`) || !strings.Contains(mcp, `"devops"`) || strings.Index(mcp, "github") > strings.Index(mcp, "devops") {
		t.Errorf(".mcp.json:\n%s", mcp)
	}
	if _, err := scaffold.ParseObject([]byte(settings)); err != nil {
		t.Errorf("settings.json is no longer valid JSON: %v", err)
	}
}

func TestInitRejectsBrokenSettings(t *testing.T) {
	project := newProject(t)
	writeFile(t, filepath.Join(project, ".claude", "settings.json"), `{"permissions": [`)
	var out bytes.Buffer
	err := initProject(initOptions{dir: project, sandbox: true}, testEnv(t, "kind-dev"), &out)
	if err == nil || !strings.Contains(err.Error(), "settings.json") {
		t.Errorf("err = %v", err)
	}
}

func TestInitKeepsTheUsersTriagerUnlessForced(t *testing.T) {
	project := newProject(t)
	env := testEnv(t, "kind-dev")
	triager := filepath.Join(project, ".claude", "agents", "triager.md")
	writeFile(t, triager, "my own triager\n")

	out := runInitTest(t, initOptions{dir: project, sandbox: true}, env)
	if readFile(t, triager) != "my own triager\n" {
		t.Error("init replaced the user's triager without -force")
	}
	if !strings.Contains(out, "kept your .claude/agents/triager.md") {
		t.Errorf("output should say it kept the file:\n%s", out)
	}

	runInitTest(t, initOptions{dir: project, sandbox: true, force: true}, env)
	if got := readFile(t, triager); !strings.Contains(got, "name: triager") {
		t.Errorf("-force didn't replace it:\n%s", got)
	}
}

func TestInitIgnoresAnApplicationsConfig(t *testing.T) {
	project := newProject(t)
	env := testEnv(t, "kind-dev")
	appConfig := filepath.Join(project, "config", "config.yaml")
	writeFile(t, appConfig, "database:\n  host: localhost\n")

	runInitTest(t, initOptions{dir: project, sandbox: true}, env)
	if got := readFile(t, appConfig); got != "database:\n  host: localhost\n" {
		t.Errorf("the application's config changed:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(project, "config", "policy.yaml")); err == nil {
		t.Error("wrote policy.yaml next to the application's config")
	}
	if _, err := config.Load(env.userConfig); err != nil {
		t.Errorf("no user config: %v", err)
	}
	if mcp := readFile(t, filepath.Join(project, ".mcp.json")); !strings.Contains(mcp, jsonText(env.userConfig)) {
		t.Errorf(".mcp.json should use the user config:\n%s", mcp)
	}
}

func TestInitUsesTheProjectsDevopsConfig(t *testing.T) {
	project := newProject(t)
	env := testEnv(t) // kubectl is never asked
	env.contexts = func() ([]string, error) { t.Error("listed contexts although a config exists"); return nil, nil }
	cfgPath := filepath.Join(project, "config", "config.yaml")
	writeFile(t, cfgPath, "environments:\n  dev: {k8s_context: kind-dev, autonomy: high}\n")

	out := runInitTest(t, initOptions{dir: project, sandbox: true}, env)
	if !strings.Contains(out, "using the config at "+cfgPath) {
		t.Errorf("output:\n%s", out)
	}
	if _, err := os.Stat(env.userConfig); err == nil {
		t.Error("wrote a user config although the project has one")
	}
	// The default change store and audit log are inside the project: keep
	// them out of git, and out of the agent's reach.
	gi := readFile(t, filepath.Join(project, ".gitignore"))
	if !strings.Contains(gi, "/state/changes\n") || !strings.Contains(gi, "/audit/audit.jsonl\n") {
		t.Errorf(".gitignore:\n%s", gi)
	}
	settings := readFile(t, filepath.Join(project, ".claude", "settings.json"))
	if !strings.Contains(settings, `"Edit(/state/changes/**)"`) {
		t.Errorf("settings.json should protect the change store:\n%s", settings)
	}
}

func TestInitNoContexts(t *testing.T) {
	project := newProject(t)
	env := testEnv(t)
	out := runInitTest(t, initOptions{dir: project, sandbox: true}, env)
	if !strings.Contains(out, "kubectl has no contexts") {
		t.Errorf("output:\n%s", out)
	}
	if got := readFile(t, env.userConfig); !strings.Contains(got, "CHANGE-ME") {
		t.Errorf("config:\n%s", got)
	}
}

func TestEnvName(t *testing.T) {
	for ctx, want := range map[string]string{
		"arn:aws:eks:eu-west-1:123456789012:cluster/prod-eu": "prod-eu",
		"kind-dev":                     "kind-dev",
		"admin@staging":                "staging",
		"gke_proj_zone_Cluster":        "gke-proj-zone-cluster",
		"___":                          "env",
		strings.Repeat("a", 40) + "-x": strings.Repeat("a", 32),
		"minikube":                     "minikube",
	} {
		if got := envName(ctx); got != want {
			t.Errorf("envName(%q) = %q, want %q", ctx, got, want)
		}
	}
}

func TestNewConfigDeduplicatesNames(t *testing.T) {
	data, _ := newConfig([]string{"a@prod", "b@prod", "minikube"}, "/state")
	cfg, err := config.Parse(data)
	if err != nil {
		t.Fatalf("%v\n%s", err, data)
	}
	if got := strings.Join(cfg.EnvNames(), ","); got != "minikube,prod,prod-2" {
		t.Errorf("envs = %s", got)
	}
	if cfg.Environments["minikube"].Autonomy != config.AutonomyHigh || cfg.Environments["prod-2"].Autonomy != config.AutonomyLow {
		t.Errorf("autonomy: %+v", cfg.Environments)
	}
}

func TestInitNotesTheSandboxOnWindows(t *testing.T) {
	env := testEnv(t, "kind-dev")
	env.goos = "windows"
	out := runInitTest(t, initOptions{dir: newProject(t), sandbox: true, dryRun: true}, env)
	if !strings.Contains(out, "doesn't run on native Windows") {
		t.Errorf("output:\n%s", out)
	}
}

// jsonText is s as it appears inside a JSON string (Windows paths have
// their backslashes doubled).
func jsonText(s string) string {
	b, _ := json.Marshal(s)
	return strings.Trim(string(b), `"`)
}
