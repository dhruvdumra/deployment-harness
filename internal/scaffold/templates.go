package scaffold

import (
	"embed"
	"strings"
)

//go:embed templates
var templates embed.FS

// Policy is the default policy.yaml, as shipped in config/policy.yaml.
func Policy() []byte {
	b, _ := templates.ReadFile("templates/policy.yaml")
	return b
}

// ProjectFiles returns the files init writes under .claude/, keyed by path
// relative to the project: the triage subagent, restricted to the server's
// read tools, and the skills.
func ProjectFiles(tools []Tool) map[string][]byte {
	agent, _ := templates.ReadFile("templates/agents/triager.md")
	rollback, _ := templates.ReadFile("templates/skills/deploy-rollback/SKILL.md")
	triage, _ := templates.ReadFile("templates/skills/incident-triage/SKILL.md")
	tfChange, _ := templates.ReadFile("templates/skills/terraform-change/SKILL.md")
	return map[string][]byte{
		".claude/agents/triager.md":                []byte(strings.Replace(string(agent), "{{TOOLS}}", strings.Join(ReadTools(tools), ", "), 1)),
		".claude/skills/deploy-rollback/SKILL.md":  rollback,
		".claude/skills/incident-triage/SKILL.md":  triage,
		".claude/skills/terraform-change/SKILL.md": tfChange,
	}
}
