package guard

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/config"
)

// HookInput is what Claude Code sends a PreToolUse hook on stdin.
type HookInput struct {
	SessionID      string         `json:"session_id"`
	Cwd            string         `json:"cwd"`
	PermissionMode string         `json:"permission_mode"`
	HookEventName  string         `json:"hook_event_name"`
	ToolName       string         `json:"tool_name"`
	ToolInput      map[string]any `json:"tool_input"`
	AgentType      string         `json:"agent_type,omitempty"`
}

// HookOutput is a PreToolUse decision.
type HookOutput struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// DefaultCredentials are where infrastructure CLIs keep credentials.
var DefaultCredentials = []string{
	"~/.kube", "~/.aws", "~/.config/gcloud", "~/.azure", "~/.vault-token",
	"~/.terraform.d/credentials.tfrc.json", "~/.config/doctl", "~/.oci",
}

// FromConfig builds the guard for a project. cfg may be nil when the
// project has no config: the CLI and credential rules still apply.
func FromConfig(cfg *config.Config, projectDir, home string) (*Guard, error) {
	o := Options{Home: home, Credentials: DefaultCredentials}
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		o.Credentials = append(o.Credentials, filepath.SplitList(kc)...)
	}
	// The agent's own settings decide which hooks and permissions apply.
	for _, p := range []string{".claude/settings.json", ".claude/settings.local.json", ".mcp.json"} {
		o.Confirm = append(o.Confirm, filepath.Join(projectDir, p))
	}
	o.Confirm = append(o.Confirm, "~/.claude/settings.json", "~/.claude.json")
	if cfg != nil {
		o.Protected = []string{cfg.ChangesDir(), cfg.AuditPath()}
		o.Confirm = append(o.Confirm, cfg.Path)
		if p, _ := cfg.PolicyPath(); p != "" {
			o.Confirm = append(o.Confirm, p)
		}
		for _, name := range cfg.EnvNames() {
			if kc := cfg.Environments[name].Kubeconfig; kc != "" {
				o.Credentials = append(o.Credentials, cfg.Resolve(kc))
			}
		}
		o.Block, o.Allow = cfg.Guard.Block, cfg.Guard.Allow
	}
	return New(o)
}

// LoadConfig finds the config the guard should use: the -config flag, then
// $DEVOPS_CONFIG, then config/config.yaml in the project, then the user's
// config. It returns nil, nil when there is none.
func LoadConfig(flagPath, projectDir string) (*config.Config, error) {
	path := flagPath
	if path == "" {
		path = os.Getenv(config.EnvVar)
	}
	if path == "" && projectDir != "" {
		if p := filepath.Join(projectDir, config.DefaultPath); fileExists(p) {
			path = p
		}
	}
	if path == "" {
		if p := config.UserPath(); p != "" && fileExists(p) {
			path = p
		}
	}
	if path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) && projectDir != "" {
		path = filepath.Join(projectDir, path)
	}
	return config.Load(path)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Hook runs `devops-mcp guard`: it reads one PreToolUse event from Stdin
// and writes a decision to Stdout. Allowed calls produce no output.
type Hook struct {
	ConfigPath string
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	Getenv     func(string) string
	Home       string
}

// Run returns the process exit code. Input it can't understand exits 2,
// which Claude Code treats as a block: a guard that can't read the call
// must not let it through.
func (h *Hook) Run() int {
	data, err := io.ReadAll(io.LimitReader(h.Stdin, 8<<20))
	if err != nil {
		return h.fail("reading the hook input: %v", err)
	}
	var in HookInput
	if err := json.Unmarshal(data, &in); err != nil {
		return h.fail("the hook input is not JSON (%v); is `devops-mcp guard` registered as a PreToolUse command hook?", err)
	}
	if in.HookEventName != "" && in.HookEventName != "PreToolUse" {
		return 0
	}
	projectDir := h.Getenv("CLAUDE_PROJECT_DIR")
	if projectDir == "" {
		projectDir = in.Cwd
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd = projectDir
	}

	cfg, cfgErr := LoadConfig(h.ConfigPath, projectDir)
	g, err := FromConfig(cfg, projectDir, h.Home)
	if err != nil {
		return h.fail("%v", err)
	}
	v := g.Check(Call{Tool: in.ToolName, Input: in.ToolInput, Cwd: cwd})
	if cfgErr != nil && v.Decision == Allow && touchesInfra(in) {
		// Without the config the guard doesn't know where the change store
		// is. Blocking everything would lock the user out of fixing it, so
		// only calls that look infrastructure-related are held back.
		v = verdict([]Finding{{Deny, "unanalyzable", fmt.Sprintf(
			"The devops config could not be loaded (%v), so the guard can't check this call. Fix the config first "+
				"(`devops-mcp check`).", cfgErr)}})
	}
	if v.Decision == Allow {
		return 0
	}
	if cfg != nil {
		h.audit(cfg, in, v)
	}
	var out HookOutput
	out.HookSpecificOutput.HookEventName = "PreToolUse"
	out.HookSpecificOutput.PermissionDecision = v.Decision.String()
	out.HookSpecificOutput.PermissionDecisionReason = "[devops guard] " + v.Reason()
	if err := json.NewEncoder(h.Stdout).Encode(out); err != nil {
		return h.fail("writing the decision: %v", err)
	}
	return 0
}

func touchesInfra(in HookInput) bool {
	b, _ := json.Marshal(in.ToolInput)
	s := string(b)
	for _, c := range builtinCLIs {
		if strings.Contains(s, c.name) {
			return true
		}
	}
	return strings.Contains(s, "state/changes") || strings.Contains(s, "audit.jsonl")
}

func (h *Hook) fail(format string, args ...any) int {
	fmt.Fprintf(h.Stderr, "devops guard: "+format+"\n", args...)
	return 2
}

// audit records denied and held calls, so the log shows what the agent
// tried as well as what it did. A failure to write is reported, not fatal:
// the decision itself must still reach Claude Code.
func (h *Hook) audit(cfg *config.Config, in HookInput, v Verdict) {
	l, err := audit.New(cfg.AuditPath())
	if err != nil {
		fmt.Fprintf(h.Stderr, "devops guard: audit log: %v\n", err)
		return
	}
	args := map[string]any{"tool": in.ToolName}
	for _, k := range []string{"command", "file_path", "notebook_path", "path"} {
		if s, ok := in.ToolInput[k].(string); ok {
			args[k] = shorten(s, 2000)
		}
	}
	if in.AgentType != "" {
		args["agent"] = in.AgentType
	}
	status := audit.StatusDenied
	if v.Decision == Ask {
		status = audit.StatusOK
	}
	if err := l.Record(audit.Event{
		Tool: "guard", Args: args, Status: status, Error: v.Reason(), Decision: v.Decision.String(),
	}); err != nil {
		fmt.Fprintf(h.Stderr, "devops guard: audit log: %v\n", err)
	}
}
