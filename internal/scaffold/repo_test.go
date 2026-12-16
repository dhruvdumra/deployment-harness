package scaffold_test

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/scaffold"
	"github.com/dhruvdumra/deployment-harness/internal/server"
)

var update = flag.Bool("update", false, "rewrite this repository's .claude/ files from the scaffold")

// The repository's own Claude Code setup is what `devops-mcp init` would
// write for it, except that the hook runs the guard built from this working
// tree (scripts/devops-mcp-dev.sh), so contributors always run the guard they
// are editing, and the sandbox lets the Go toolchain fetch modules. The
// script falls back to the last build that worked, so a compile error can't
// block every tool call. It runs in bash: Git Bash on Windows.
func repoFiles(t *testing.T) map[string][]byte {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(filepath.Join(root, "config/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	changesDir, auditPath := cfg.ChangesDir(), cfg.AuditPath()
	// Build the server against throwaway state, only to list its tools.
	cfg.Audit.Path = filepath.Join(t.TempDir(), "audit.jsonl")
	cfg.Changes.Dir = filepath.Join(t.TempDir(), "changes")
	srv, err := server.New(cfg, server.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var tools []scaffold.Tool
	for _, name := range srv.Tools {
		tools = append(tools, scaffold.Tool{Name: name, Risk: srv.Risk(name)})
	}
	o := scaffold.Options{
		ProjectDir:     root,
		Tools:          tools,
		HookShell:      `bash "$CLAUDE_PROJECT_DIR/scripts/devops-mcp-dev.sh" guard -config "$CLAUDE_PROJECT_DIR/config/config.yaml"`,
		HookTimeout:    120, // the first run compiles
		ChangesDir:     changesDir,
		AuditPath:      auditPath,
		Sandbox:        true,
		AllowedDomains: []string{"proxy.golang.org", "sum.golang.org", "storage.googleapis.com", "github.com", "*.githubusercontent.com"},
	}
	settings := scaffold.NewObject()
	if _, err := scaffold.Apply(settings, o); err != nil {
		t.Fatal(err)
	}
	data, err := scaffold.Format(settings)
	if err != nil {
		t.Fatal(err)
	}
	files := scaffold.ProjectFiles(tools)
	files[".claude/settings.json"] = data
	files["config/policy.yaml"] = scaffold.Policy()
	abs := map[string][]byte{}
	for name, body := range files {
		abs[filepath.Join(root, name)] = body
	}
	return abs
}

func TestRepositoryClaudeConfigIsCurrent(t *testing.T) {
	for path, want := range repoFiles(t) {
		if *update {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s is out of date with internal/scaffold: run `go test ./internal/scaffold -update` (or edit the template, not the copy)", path)
		}
	}
}
