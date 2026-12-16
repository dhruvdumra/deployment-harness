package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/scaffold"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

type initOptions struct {
	config  string
	dir     string
	sandbox bool
	force   bool
	dryRun  bool
}

func (o *initOptions) register(fs *flag.FlagSet) {
	fs.StringVar(&o.dir, "dir", ".", "the project to set up (where you run Claude Code)")
	fs.BoolVar(&o.sandbox, "sandbox", true, "turn on Claude Code's Bash sandbox, strict, with kubeconfigs hidden")
	fs.BoolVar(&o.force, "force", false, "replace the triager subagent and skills if they differ")
	fs.BoolVar(&o.dryRun, "dry-run", false, "show what would change without writing anything")
}

// initEnv is what init needs from the machine; tests replace it.
type initEnv struct {
	executable string // the devops-mcp to run from .mcp.json and the hook
	home       string
	userConfig string                       // where a new config is written
	stateDir   string                       // where a new config keeps the audit log and changes
	contexts   func() ([]string, error)     // kubectl contexts
	lookPath   func(string) (string, error) // for the sandbox's prerequisites
	goos       string
}

func realInitEnv() initEnv {
	home, _ := os.UserHomeDir()
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		state = "~/.local/state"
		if runtime.GOOS == "windows" {
			if dir, err := os.UserCacheDir(); err == nil { // %LocalAppData%
				state = dir
			}
		}
	}
	return initEnv{
		executable: selfPath(),
		home:       home,
		userConfig: config.UserPath(),
		stateDir:   filepath.Join(state, "devops-mcp"),
		contexts:   kubeContexts,
		lookPath:   exec.LookPath,
		goos:       runtime.GOOS,
	}
}

// selfPath is the path to write into settings: the devops-mcp on PATH when
// that is this binary (a stable path like /opt/homebrew/bin/devops-mcp
// rather than a versioned one it links to), else this binary's own path.
func selfPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "devops-mcp"
	}
	if strings.Contains(exe, "go-build") {
		return "devops-mcp" // `go run`: the binary is temporary
	}
	if p, err := exec.LookPath("devops-mcp"); err == nil {
		a, _ := filepath.EvalSymlinks(p)
		b, _ := filepath.EvalSymlinks(exe)
		if a == b {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
		}
	}
	return exe
}

func kubeContexts() ([]string, error) {
	ex := &executor.Executor{Timeout: 15 * time.Second}
	res, err := ex.Run(context.Background(), []string{"kubectl", "config", "get-contexts", "--output=name"}, executor.Options{})
	if err != nil {
		return nil, err
	}
	if !res.OK() {
		return nil, errors.New(strings.TrimSpace(res.Stderr))
	}
	return strings.Fields(res.Stdout), nil
}

func runInit(o initOptions, stdout, stderr io.Writer) int {
	if err := initProject(o, realInitEnv(), stdout); err != nil {
		fmt.Fprintf(stderr, "devops-mcp init: %v\n", err)
		return 1
	}
	return 0
}

// pendingWrite is one file init will write.
type pendingWrite struct {
	path string
	data []byte
	what string
}

func initProject(o initOptions, env initEnv, out io.Writer) error {
	project, err := filepath.Abs(o.dir)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(project); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", project)
	}
	var writes []pendingWrite
	var notes []string

	// 1. The config: the one given, the project's own, the user's, or a new
	// user config made from the kubectl contexts.
	cfgPath := o.config
	if cfgPath == "" {
		if p := filepath.Join(project, config.DefaultPath); hasEnvironments(p) {
			cfgPath = p
		} else {
			cfgPath = env.userConfig
		}
	}
	cfgPath, err = filepath.Abs(cfgPath)
	if err != nil {
		return err
	}
	var cfg *config.Config
	if _, err := os.Stat(cfgPath); err == nil {
		if cfg, err = config.Load(cfgPath); err != nil {
			return err
		}
		notes = append(notes, "using the config at "+cfgPath)
	} else if o.config != "" {
		return fmt.Errorf("no config at %s", cfgPath)
	} else {
		contexts, cerr := env.contexts()
		data, envs := newConfig(contexts, env.stateDir)
		if cfg, err = config.Parse(data); err != nil {
			return fmt.Errorf("generated config is invalid (please report this): %w", err)
		}
		cfg.Path, cfg.Root = cfgPath, filepath.Dir(cfgPath)
		writes = append(writes, pendingWrite{cfgPath, data, "config"})
		policyPath := filepath.Join(filepath.Dir(cfgPath), "policy.yaml")
		if _, err := os.Stat(policyPath); errors.Is(err, fs.ErrNotExist) {
			writes = append(writes, pendingWrite{policyPath, scaffold.Policy(), "policy (the defaults, to edit)"})
		}
		switch {
		case cerr != nil:
			notes = append(notes, fmt.Sprintf("could not list kubectl contexts (%v): edit the placeholder environment in %s", cerr, cfgPath))
		case len(contexts) == 0:
			notes = append(notes, "kubectl has no contexts: edit the placeholder environment in "+cfgPath)
		}
		notes = append(notes, envs...)
	}

	// 2. The server's tools, to write permission rules for. Built against
	// throwaway state so a dry run changes nothing.
	probe := *cfg
	tmp, err := os.MkdirTemp("", "devops-mcp-init-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	probe.Audit.Path = filepath.Join(tmp, "audit.jsonl")
	probe.Changes.Dir = filepath.Join(tmp, "changes")
	if probe.PolicyFile == "" && cfg.Path != "" {
		if p, _ := cfg.PolicyPath(); p != "" {
			if _, err := os.Stat(p); err == nil {
				probe.PolicyFile = p
			}
		}
	}
	srv, err := server.New(&probe, server.Options{})
	if err != nil {
		return err
	}
	var tools []scaffold.Tool
	for _, t := range srv.Tools {
		tools = append(tools, scaffold.Tool{Name: t, Risk: srv.Risk(t)})
	}
	var kubeconfigs []string
	for _, name := range cfg.EnvNames() {
		if kc := cfg.Environments[name].Kubeconfig; kc != "" {
			kubeconfigs = append(kubeconfigs, cfg.Resolve(kc))
		}
	}

	// 3. .mcp.json
	mcpPath := filepath.Join(project, ".mcp.json")
	mcp, err := readObject(mcpPath)
	if err != nil {
		return err
	}
	note, err := scaffold.MCPServer(mcp, env.executable, []string{"-config", cfgPath})
	if err != nil {
		return err
	}
	if w, err := objectWrite(mcpPath, mcp, ".mcp.json: "+note); err != nil {
		return err
	} else if w != nil {
		writes = append(writes, *w)
	}

	// 4. .claude/settings.json
	settingsPath := filepath.Join(project, ".claude", "settings.json")
	settings, err := readObject(settingsPath)
	if err != nil {
		return err
	}
	changed, err := scaffold.Apply(settings, scaffold.Options{
		ProjectDir: project, Home: env.home, Tools: tools,
		HookCommand: env.executable, HookArgs: []string{"guard", "-config", cfgPath}, HookTimeout: 30,
		ChangesDir: cfg.ChangesDir(), AuditPath: cfg.AuditPath(), Kubeconfigs: kubeconfigs,
		Sandbox: o.sandbox,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", settingsPath, err)
	}
	if w, err := objectWrite(settingsPath, settings, ".claude/settings.json: "+strings.Join(changed, "; ")); err != nil {
		return err
	} else if w != nil {
		writes = append(writes, *w)
	}

	// 5. The subagent and skills, unless the user has their own.
	files := scaffold.ProjectFiles(tools)
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		p := filepath.Join(project, rel)
		have, err := os.ReadFile(p)
		switch {
		case err == nil && bytes.Equal(have, files[rel]):
			continue
		case err == nil && !o.force:
			notes = append(notes, fmt.Sprintf("kept your %s (it differs from the current one; -force replaces it)", rel))
			continue
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		}
		writes = append(writes, pendingWrite{p, files[rel], rel})
	}

	// 6. Keep the change store and audit log out of git when they live in
	// the project.
	if w := gitignoreWrite(project, cfg.ChangesDir(), cfg.AuditPath()); w != nil {
		writes = append(writes, *w)
	}

	if o.sandbox && env.goos == "windows" {
		notes = append(notes, "Claude Code's sandbox doesn't run on native Windows (it does in WSL 2): there, the guard hook "+
			"and the permission rules are what keep the agent's shell away from your clusters")
	}
	if o.sandbox && env.goos == "linux" {
		for _, bin := range []string{"bwrap", "socat"} {
			if _, err := env.lookPath(bin); err != nil {
				notes = append(notes, "the sandbox needs bubblewrap and socat on Linux (apt-get install bubblewrap socat); "+
					"without them Claude Code runs commands unsandboxed, with a warning")
				break
			}
		}
	}

	// Report, then write.
	verb := "Wrote"
	if o.dryRun {
		verb = "Would write"
	}
	if len(writes) == 0 {
		fmt.Fprintf(out, "%s is already set up; nothing to change.\n", project)
	} else {
		fmt.Fprintf(out, "%s:\n", verb)
		for _, w := range writes {
			fmt.Fprintf(out, "  %-44s %s\n", rel(project, w.path), w.what)
		}
	}
	if len(notes) > 0 {
		fmt.Fprintln(out, "\nNotes:")
		for _, n := range notes {
			fmt.Fprintf(out, "  - %s\n", n)
		}
	}
	if o.dryRun {
		return nil
	}
	for _, w := range writes {
		if err := os.MkdirAll(filepath.Dir(w.path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(w.path, w.data, 0o644); err != nil {
			return err
		}
	}
	approve := "devops-approve"
	if cfgPath != env.userConfig && cfgPath != filepath.Join(project, config.DefaultPath) {
		approve = "DEVOPS_CONFIG=" + cfgPath + " devops-approve"
	}
	fmt.Fprintf(out, `
Next:
  1. Check the environments:   devops-mcp check -config %s
  2. Start Claude Code in %s and approve the devops MCP server
     (or run /mcp in a session that is already open).
  3. Ask it something, e.g. "why is <app> failing in <env>?"
  4. When it proposes a change that needs approval, run in your own terminal:
       %s
`, cfgPath, project, approve)
	return nil
}

func rel(base, p string) string {
	if r, err := filepath.Rel(base, p); err == nil && !strings.HasPrefix(r, "..") {
		return r
	}
	return p
}

func hasEnvironments(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var top map[string]any
	if yaml.Unmarshal(data, &top) != nil {
		return false
	}
	_, ok := top["environments"]
	return ok
}

func readObject(path string) (*scaffold.Object, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return scaffold.NewObject(), nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return scaffold.NewObject(), nil
	}
	o, err := scaffold.ParseObject(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w (fix it, or move it away, and run init again)", path, err)
	}
	return o, nil
}

// objectWrite returns the write for a JSON file, or nil if it wouldn't change.
func objectWrite(path string, o *scaffold.Object, what string) (*pendingWrite, error) {
	data, err := scaffold.Format(o)
	if err != nil {
		return nil, err
	}
	if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, data) {
		return nil, nil
	}
	return &pendingWrite{path, data, what}, nil
}

func gitignoreWrite(project string, paths ...string) *pendingWrite {
	if _, err := os.Stat(filepath.Join(project, ".git")); err != nil {
		return nil
	}
	path := filepath.Join(project, ".gitignore")
	have, _ := os.ReadFile(path)
	lines := strings.Split(string(have), "\n")
	var add []string
	for _, p := range paths {
		r, err := filepath.Rel(project, p)
		if err != nil || strings.HasPrefix(r, "..") {
			continue
		}
		entry := "/" + filepath.ToSlash(r)
		if !slices.Contains(lines, entry) && !slices.Contains(lines, entry+"/") && !slices.Contains(add, entry) {
			add = append(add, entry)
		}
	}
	if len(add) == 0 {
		return nil
	}
	data := string(have)
	if data != "" && !strings.HasSuffix(data, "\n") {
		data += "\n"
	}
	data += "\n# devops-mcp: proposed changes and the audit log are local records\n" + strings.Join(add, "\n") + "\n"
	return &pendingWrite{path, []byte(data), "ignore the change store and audit log"}
}

var (
	invalidEnvChars = regexp.MustCompile(`[^a-z0-9-]+`)
	// Clusters that only exist on this machine: the agent may change them
	// without asking.
	localContextRE = regexp.MustCompile(`^(kind-|k3d-|minikube$|docker-desktop$|docker-for-desktop$|rancher-desktop$|orbstack$|colima)`)
)

// envName turns a kubectl context into an environment name:
// arn:aws:eks:eu-west-1:123:cluster/prod-eu becomes prod-eu.
func envName(ctx string) string {
	if i := strings.LastIndexAny(ctx, "/"); i >= 0 && i < len(ctx)-1 {
		ctx = ctx[i+1:]
	}
	if at := strings.LastIndex(ctx, "@"); at >= 0 && at < len(ctx)-1 {
		ctx = ctx[at+1:] // user@cluster
	}
	n := strings.Trim(invalidEnvChars.ReplaceAllString(strings.ToLower(ctx), "-"), "-")
	if len(n) > 32 {
		n = strings.Trim(n[:32], "-")
	}
	if n == "" {
		n = "env"
	}
	return n
}

// newConfig writes a config with one environment per kubectl context, and
// returns notes on what it chose.
func newConfig(contexts []string, stateDir string) ([]byte, []string) {
	var b strings.Builder
	b.WriteString(`# devops-mcp configuration, written by ` + "`devops-mcp init`" + `.
#
# Each environment is one place the agent may work; every infrastructure tool
# call names one explicitly. autonomy decides what the agent may do there
# (see policy.yaml next to this file):
#   high    writes are applied without approval; destructive changes need it
#   medium  every change needs approval with devops-approve
#   low     changes need approval; destructive ones are refused
#
# Give each environment least-privilege credentials: k8s_context for reads,
# and optionally k8s_write_context for changes (see the RBAC section of the
# README). Run ` + "`devops-mcp check`" + ` after editing.
environments:
`)
	var notes []string
	used := map[string]bool{}
	if len(contexts) == 0 {
		b.WriteString("  dev:\n    k8s_context: CHANGE-ME   # a context from `kubectl config get-contexts`\n    autonomy: low\n")
	}
	for _, ctx := range contexts {
		name := envName(ctx)
		for i := 2; used[name]; i++ {
			name = fmt.Sprintf("%s-%d", strings.TrimRight(name[:min(len(name), 29)], "-"), i)
		}
		used[name] = true
		autonomy, why := "low", ""
		if localContextRE.MatchString(ctx) {
			autonomy, why = "high", "   # a local cluster"
		}
		q, _ := yaml.Marshal(ctx)
		fmt.Fprintf(&b, "  %s:\n    k8s_context: %s    autonomy: %s%s\n", name, string(q), autonomy, why)
		notes = append(notes, fmt.Sprintf("environment %q uses context %s with autonomy %s", name, ctx, autonomy))
	}
	fmt.Fprintf(&b, `
modules:
  k8s: true

# Kept outside your projects, so the agent's sandboxed shell can't write them.
audit:
  path: %s
changes:
  dir: %s
`, yamlString(stateFile(stateDir, "audit.jsonl")), yamlString(stateFile(stateDir, "changes")))
	return []byte(b.String()), notes
}

// stateFile joins a name onto the state directory, keeping a leading ~/
// for the config to expand.
func stateFile(dir, name string) string {
	if strings.HasPrefix(dir, "~/") {
		return dir + "/" + name
	}
	return filepath.Join(dir, name)
}

// yamlString quotes s for YAML when it needs it (Windows paths do).
func yamlString(s string) string {
	q, _ := yaml.Marshal(s)
	return strings.TrimSuffix(string(q), "\n")
}
