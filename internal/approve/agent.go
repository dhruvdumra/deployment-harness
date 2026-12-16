package approve

import (
	"path/filepath"
	"slices"
	"strings"
)

// agentMarkers are environment variables AI coding agents set in the shells
// they run commands in.
var agentMarkers = []string{"CLAUDECODE", "CODEX_SANDBOX", "GEMINI_CLI", "AI_AGENT"}

// agentNames are the process names of AI coding agents. A person approving
// a change runs devops-approve from a terminal; when one of these is among
// its ancestors, the agent is (directly or not) the one running it.
var agentNames = []string{"claude", "claude-code", "codex", "gemini", "cursor-agent", "aider", "goose", "opencode", "amp"}

// runtimes host agents written in JavaScript or Python: for them the agent's
// name is in the script path, e.g. `node /usr/lib/node_modules/@anthropic-ai/claude-code/cli.js`.
var runtimes = []string{"node", "nodejs", "bun", "deno", "python", "python3"}

// proc is one process in the ancestry.
type proc struct {
	pid  int
	comm string   // the executable's short name
	argv []string // may be empty when it can't be read
}

// isAgent reports whether p is an AI agent, and its name.
func (p proc) isAgent() (string, bool) {
	if slices.Contains(agentNames, p.comm) {
		return p.comm, true
	}
	if len(p.argv) == 0 {
		return "", false
	}
	if base := filepath.Base(p.argv[0]); slices.Contains(agentNames, base) {
		return base, true
	}
	if !slices.Contains(runtimes, filepath.Base(p.argv[0])) && !slices.Contains(runtimes, p.comm) {
		return "", false
	}
	for _, a := range p.argv[1:] {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if strings.Contains(a, "@anthropic-ai/claude-code") {
			return "claude", true
		}
		if base := strings.TrimSuffix(filepath.Base(a), filepath.Ext(a)); slices.Contains(agentNames, base) {
			return base, true
		}
		break // only the script, not its arguments
	}
	return "", false
}

// AgentAncestor walks up from the current process and returns the first AI
// agent it finds, if any. On systems where processes can't be inspected it
// finds nothing.
func AgentAncestor() (name string, pid int, found bool) {
	return findAgent(osGetppid(), readProc)
}

func findAgent(start int, read func(pid int) (proc, int, bool)) (string, int, bool) {
	pid := start
	for range 64 { // ancestry is short; this only bounds a cycle
		if pid <= 1 {
			return "", 0, false
		}
		p, ppid, ok := read(pid)
		if !ok {
			return "", 0, false
		}
		if name, agent := p.isAgent(); agent {
			return name, p.pid, true
		}
		pid = ppid
	}
	return "", 0, false
}
