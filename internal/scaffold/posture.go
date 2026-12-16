package scaffold

import (
	"slices"
	"strings"
)

// Check is one line of the guardrails report.
type Check struct {
	OK     bool
	Name   string
	Detail string
}

// SettingsFile is one Claude Code settings file and where it came from.
type SettingsFile struct {
	Path     string
	Settings *Object
}

// Posture reports which of the agent-side guardrails are in force, given
// the settings files Claude Code would read for a project (user, project,
// local). Later files win for scalar settings, as in Claude Code; lists and
// hooks merge.
func Posture(files []SettingsFile) []Check {
	var (
		guard, guardBlocks, hooksOff bool
		allow, ask, deny             []string
		sandbox                      = map[string]any{}
		hiddenKube                   bool
	)
	for _, f := range files {
		s := f.Settings
		if v, _ := s.Get("disableAllHooks"); v == true {
			hooksOff = true
		}
		if p, ok := s.Get("permissions"); ok {
			if po, ok := p.(*Object); ok {
				a, _ := po.Strings("allow")
				k, _ := po.Strings("ask")
				d, _ := po.Strings("deny")
				allow, ask, deny = append(allow, a...), append(ask, k...), append(deny, d...)
			}
		}
		if h, ok := s.Get("hooks"); ok {
			if ho, ok := h.(*Object); ok {
				pre, _ := ho.Get("PreToolUse")
				entries, _ := pre.([]any)
				for _, e := range entries {
					m, ok := e.(*Object)
					if !ok {
						continue
					}
					matcher, _ := m.Get("matcher")
					ms, _ := matcher.(string)
					if !matchesTool(ms, "Bash") {
						continue
					}
					hs, _ := m.Get("hooks")
					list, _ := hs.([]any)
					for _, x := range list {
						if xo, ok := x.(*Object); ok && IsGuardHook(xo) {
							guard = true
							if v, _ := xo.Get("onFailure"); v == "block" {
								guardBlocks = true
							}
						}
					}
				}
			}
		}
		if sb, ok := s.Get("sandbox"); ok {
			if so, ok := sb.(*Object); ok {
				for _, k := range so.Keys() {
					v, _ := so.Get(k)
					sandbox[k] = v
				}
				if c, ok := so.Get("credentials"); ok {
					if co, ok := c.(*Object); ok {
						fs, _ := co.Get("files")
						list, _ := fs.([]any)
						for _, f := range list {
							if fo, ok := f.(*Object); ok {
								p, _ := fo.Get("path")
								if ps, _ := p.(string); strings.TrimSuffix(ps, "/") == "~/.kube" {
									hiddenKube = true
								}
							}
						}
					}
				}
			}
		}
	}
	for _, d := range deny {
		if strings.HasPrefix(d, "Read(~/.kube") {
			hiddenKube = true
		}
	}

	var out []Check
	switch {
	case !guard:
		out = append(out, Check{false, "guard hook", "not installed: the agent's shell can run kubectl, terraform and devops-approve (run `devops-mcp init`)"})
	case hooksOff:
		out = append(out, Check{false, "guard hook", "installed but disabled (disableAllHooks is set)"})
	case !guardBlocks:
		out = append(out, Check{false, "guard hook", `installed, but a guard that fails to run lets the call through (set "onFailure": "block")`})
	default:
		out = append(out, Check{true, "guard hook", "blocks infrastructure CLIs, devops-approve and writes to the change store in the agent's shell"})
	}
	apply := MCPName("apply_change")
	switch {
	case slices.Contains(deny, apply):
		out = append(out, Check{true, "apply_change", "denied: the agent can propose but never apply"})
	case slices.Contains(ask, apply):
		out = append(out, Check{true, "apply_change", "asks you before every apply"})
	case slices.Contains(allow, apply) || slices.Contains(allow, "mcp__"+ServerName+"__*"):
		out = append(out, Check{false, "apply_change", "allowed without asking: only the server's policy stands between the agent and an apply"})
	default:
		out = append(out, Check{true, "apply_change", "asks you (no rule allows it)"})
	}
	if slices.ContainsFunc(deny, func(d string) bool { return strings.HasPrefix(d, "Bash(devops-approve") }) {
		out = append(out, Check{true, "devops-approve", "denied in the agent's shell by a permission rule"})
	} else {
		out = append(out, Check{false, "devops-approve", "no permission rule denies it in the agent's shell (the guard hook and devops-approve's own checks still apply)"})
	}
	switch {
	case sandbox["enabled"] != true:
		out = append(out, Check{false, "sandbox", "off: commands the guard can't see (programs, make recipes it doesn't follow) run with your credentials and network"})
	case sandbox["allowUnsandboxedCommands"] != false:
		out = append(out, Check{false, "sandbox", "on, but the agent may retry commands outside it (set allowUnsandboxedCommands: false)"})
	default:
		out = append(out, Check{true, "sandbox", "on and strict"})
	}
	if hiddenKube {
		out = append(out, Check{true, "kubeconfig", "hidden from the agent (~/.kube)"})
	} else {
		out = append(out, Check{false, "kubeconfig", "readable by the agent: deny Read(~/.kube/**) and hide it from the sandbox"})
	}
	return out
}

// matchesTool reports whether a hook matcher selects tool: exact names
// split by | or ",", or "*" / empty for all tools. Regex matchers are taken
// to match.
func matchesTool(matcher, tool string) bool {
	if matcher == "" || matcher == "*" {
		return true
	}
	if strings.ContainsAny(matcher, `^$.()[]{}\+?`) {
		return strings.Contains(matcher, tool)
	}
	for _, m := range strings.FieldsFunc(matcher, func(r rune) bool { return r == '|' || r == ',' }) {
		if strings.TrimSpace(m) == tool {
			return true
		}
	}
	return false
}
