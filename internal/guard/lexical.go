package guard

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

// lexical looks for runs of guarded tools in text the guard can't parse as
// shell: Python or JavaScript code, PowerShell, unparsable shell, or a whole
// command whose parts run opaquely. A tool counts as run when it is followed,
// within a few tokens, by one of its subcommands ("kubectl', 'delete"), so
// mentions in comments or file names don't trigger it. devops-approve counts
// whenever it appears.
func (a *analyzer) lexical(text, what string) {
	for _, m := range a.g.nameRE().FindAllStringSubmatchIndex(text, -1) {
		name := text[m[2]:m[3]]
		c := a.g.clis[name]
		if c == nil {
			continue
		}
		if c.always {
			a.add(Deny, "approve", "Approvals must come from a person: never run devops-approve, in any form (%s "+
				"mentions it). Show the user the change (get_change) and ask them to run `devops-approve <change_id>` "+
				"in their own terminal.", what)
			continue
		}
		rest := text[m[3]:min(len(text), m[3]+160)]
		if i := strings.IndexAny(rest, "\n;|&"); i >= 0 {
			rest = rest[:i]
		}
		toks := tokenRE.FindAllString(rest, 8)
		for j := 0; j < len(toks) && j < 4; j++ {
			if c.isVerb(toks[j]) {
				if !c.permits(toks[j:]) {
					a.add(Deny, "infra-cli", "%s runs `%s %s`, against your infrastructure directly, bypassing the "+
						"devops MCP server's policy, approvals, redaction and audit log. Use the devops MCP tools "+
						"(mcp__devops__*) instead, or let the user run it themselves.",
						capitalize(what), name, shorten(strings.Join(toks[j:], " "), 80))
				}
				break
			}
		}
	}
}

var tokenRE = regexp.MustCompile(`-{0,2}[A-Za-z0-9][A-Za-z0-9_.:/=@+-]*`)

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// nameRE matches any guarded tool name as a whole word.
func (g *Guard) nameRE() *regexp.Regexp {
	if g.nameRx != nil {
		return g.nameRx
	}
	names := make([]string, 0, len(g.clis))
	for n := range g.clis {
		names = append(names, regexp.QuoteMeta(n))
	}
	// Longest first, so "kubectl" isn't matched as a prefix of a longer name.
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	g.nameRx = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.-]|:-|:=)(` + strings.Join(names, "|") + `)(?:$|[^A-Za-z0-9_-])`)
	return g.nameRx
}

// mentionsGuarded reports whether text names any guarded tool.
func (g *Guard) mentionsGuarded(text string) bool {
	return g.nameRE().MatchString(text)
}

// GuardedCLIs lists the tools the guard blocks, sorted.
func (g *Guard) GuardedCLIs() []string {
	var out []string
	for n := range g.clis {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}
