// Package guard decides whether a tool call an AI agent is about to make in
// its own environment (a shell command, a file edit) should run. It backs
// `devops-mcp guard`, a Claude Code PreToolUse hook.
//
// The devops MCP server makes infrastructure changes safe: policy, approvals,
// redaction, audit. All of that is moot if the agent can run `kubectl delete`
// in its shell, approve its own change with devops-approve, or edit the
// change records. The guard blocks those paths:
//
//   - infrastructure CLIs (kubectl, helm, terraform, aws, ...) are denied
//     unless the call only renders, formats, validates or prints help;
//   - devops-approve is always denied: approvals come from a person;
//   - the change store and the audit log can't be written;
//   - credentials (kubeconfigs, ~/.aws, ...) can't be read;
//   - edits to the harness's config, policy and the agent's own settings need
//     a person to confirm them.
//
// Shell commands are parsed, not pattern-matched, and the guard follows what
// the shell would run: `sh -c` strings, eval, wrappers such as sudo, xargs
// and ssh, shell scripts, make targets and npm scripts.
//
// The guard is a seatbelt, not a sandbox: an agent determined to evade it
// can, for example by writing a program that calls the Kubernetes API itself.
// The boundaries are the OS sandbox around the agent's shell, credentials the
// shell can't reach, and the RBAC of the server's own credentials.
package guard

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// Decision is what to do with a tool call.
type Decision int

const (
	Allow Decision = iota
	Ask            // a person must confirm it
	Deny
)

func (d Decision) String() string {
	switch d {
	case Ask:
		return "ask"
	case Deny:
		return "deny"
	}
	return "allow"
}

// Finding is one reason to ask or deny.
type Finding struct {
	Decision Decision
	// Rule names the check: infra-cli, approve, protected-path, credentials,
	// settings, unanalyzable.
	Rule string
	// Detail is a sentence for the agent (deny) or the person (ask).
	Detail string
}

// Verdict is the outcome for one tool call.
type Verdict struct {
	Decision Decision
	Findings []Finding
}

// Reason joins the findings that decided the verdict into one message.
func (v Verdict) Reason() string {
	var parts []string
	for _, f := range v.Findings {
		if f.Decision == v.Decision && !slices.Contains(parts, f.Detail) {
			parts = append(parts, f.Detail)
		}
	}
	if len(parts) > 3 {
		parts = append(parts[:3], fmt.Sprintf("(and %d more)", len(parts)-3))
	}
	return strings.Join(parts, " ")
}

// Options configure a Guard.
type Options struct {
	// Home is the user's home directory, for ~ in paths.
	Home string
	// Protected paths can be read but not written, moved or deleted: the
	// change store and the audit log.
	Protected []string
	// Confirm paths need a person to confirm any edit: the harness's config
	// and policy, and the agent's own settings.
	Confirm []string
	// Credentials can't be read or written: kubeconfigs, cloud credentials.
	Credentials []string
	// Block adds tools to the built-in list of guarded CLIs.
	Block []string
	// Allow adds argument patterns that may run, e.g. "aws s3 ls *".
	Allow []string
	// ReadFile reads scripts, Makefiles and package.json files the command
	// runs; it defaults to os.ReadFile. Files over maxScriptBytes are not read.
	ReadFile func(string) ([]byte, error)
	// Stat defaults to os.Stat.
	Stat func(string) (os.FileInfo, error)
}

// Guard checks tool calls.
type Guard struct {
	clis        clis
	home        string
	protected   []string
	confirm     []string
	credentials []string
	readFile    func(string) ([]byte, error)
	stat        func(string) (os.FileInfo, error)
	nameRx      *regexp.Regexp
}

// New returns a Guard.
func New(o Options) (*Guard, error) {
	t, err := newCLIs(o.Block, o.Allow)
	if err != nil {
		return nil, err
	}
	g := &Guard{clis: t, home: o.Home, readFile: o.ReadFile, stat: o.Stat}
	if g.readFile == nil {
		g.readFile = readSmallFile
	}
	if g.stat == nil {
		g.stat = os.Stat
	}
	for _, p := range o.Protected {
		g.protected = append(g.protected, g.canonical(p, "/")...)
	}
	for _, p := range o.Confirm {
		g.confirm = append(g.confirm, g.canonical(p, "/")...)
	}
	for _, p := range o.Credentials {
		g.credentials = append(g.credentials, g.canonical(p, "/")...)
	}
	return g, nil
}

const maxScriptBytes = 1 << 20

func readSmallFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxScriptBytes {
		return nil, fmt.Errorf("%s: not a regular file under %d bytes", path, maxScriptBytes)
	}
	return os.ReadFile(path)
}

// Call is one tool call, as a PreToolUse hook receives it.
type Call struct {
	Tool  string         // Bash, Write, Edit, Read, ...
	Input map[string]any // tool_input
	Cwd   string         // the agent's working directory
}

// Check decides on a tool call. A bug in the guard denies the call rather
// than letting it through unchecked.
func (g *Guard) Check(c Call) (v Verdict) {
	defer func() {
		if r := recover(); r != nil {
			v = verdict([]Finding{{Deny, "unanalyzable", fmt.Sprintf(
				"The devops guard hit an internal error checking this %s call (%v), so it was blocked. "+
					"Please report this; meanwhile simplify the command or let the user run it.", c.Tool, r)}})
		}
	}()
	var fs []Finding
	str := func(key string) string { s, _ := c.Input[key].(string); return s }
	switch c.Tool {
	case "Bash", "Monitor":
		fs = g.checkShell(str("command"), c.Cwd)
	case "PowerShell":
		// Not parsed: look for guarded tools anywhere in it.
		a := g.newAnalyzer(str("command"), c.Cwd)
		a.lexical(str("command"), "a PowerShell command")
		fs = a.findings
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		for _, key := range []string{"file_path", "notebook_path"} {
			if p := str(key); p != "" {
				fs = append(fs, g.checkPath(p, c.Cwd, accessWrite, c.Tool)...)
			}
		}
	case "Read", "Grep", "Glob":
		for _, key := range []string{"file_path", "path"} {
			if p := str(key); p != "" {
				fs = append(fs, g.checkPath(p, c.Cwd, accessRead, c.Tool)...)
			}
		}
	}
	return verdict(fs)
}

func verdict(fs []Finding) Verdict {
	v := Verdict{Findings: fs}
	for _, f := range fs {
		v.Decision = max(v.Decision, f.Decision)
	}
	return v
}

// --- paths

type access int

const (
	accessList   access = iota // names only: ls, stat, test
	accessRead                 // contents
	accessWrite                // create, modify
	accessRemove               // delete or move: also matches ancestors of a protected path
)

// canonical returns the cleaned absolute form of p (relative to cwd) and,
// when it differs, the form with symlinks resolved, so a protected path
// can't be reached through a link.
func (g *Guard) canonical(p, cwd string) []string {
	p, cwd = nativePath(p), nativePath(cwd)
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~`+string(filepath.Separator)) {
		if g.home == "" {
			return nil
		}
		p = filepath.Join(g.home, p[1:])
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	p = filepath.Clean(p)
	out := []string{p}
	if r := resolveExisting(p); r != p {
		out = append(out, r)
	}
	return out
}

// resolveExisting resolves symlinks in the longest existing prefix of p.
func resolveExisting(p string) string {
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// within reports whether p is root or inside it. On Windows paths compare
// case-insensitively, as the file system does.
func within(p, root string) bool {
	if runtime.GOOS == "windows" {
		p, root = strings.ToLower(p), strings.ToLower(root)
	}
	if p == root {
		return true
	}
	rel, err := filepath.Rel(root, p)
	return err == nil && !filepath.IsAbs(rel) && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// msysDrive matches the drive prefix of a Git Bash (MSYS) path: /c/Users/...
var msysDrive = regexp.MustCompile(`^/([A-Za-z])(/|$)`)

// nativePath turns the paths a Windows agent's shell uses into native ones:
// Git Bash writes C:\Users\me as /c/Users/me. Elsewhere it returns p as is.
func nativePath(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	if m := msysDrive.FindStringSubmatch(p); m != nil {
		p = strings.ToUpper(m[1]) + ":\\" + p[len(m[0]):]
	}
	return filepath.FromSlash(p)
}

// checkPath classifies one access to one path. via names the tool or command.
func (g *Guard) checkPath(p, cwd string, acc access, via string) []Finding {
	var out []Finding
	for _, c := range g.canonical(p, cwd) {
		for _, cred := range g.credentials {
			if within(c, cred) && acc > accessList {
				out = append(out, Finding{Deny, "credentials", fmt.Sprintf(
					"%s would access %s, which holds infrastructure credentials. Credentials are for the devops MCP "+
						"server only; never read or change them from the agent.", via, displayPath(p))})
			}
		}
		if acc < accessWrite {
			continue
		}
		for _, prot := range g.protected {
			if within(c, prot) || (acc == accessRemove && within(prot, c)) {
				out = append(out, Finding{Deny, "protected-path", fmt.Sprintf(
					"%s would modify %s, which holds the harness's change records or audit log. Only devops-mcp and "+
						"devops-approve write there; use the change tools (get_change, cancel_change, ...) instead.",
					via, displayPath(p))})
			}
		}
		for _, conf := range g.confirm {
			if within(c, conf) || (acc == accessRemove && within(conf, c)) {
				out = append(out, Finding{Ask, "settings", fmt.Sprintf(
					"%s would change %s, which controls what the agent is allowed to do. Confirm only if you asked for this change.",
					via, displayPath(p))})
			}
		}
	}
	return out
}

func displayPath(p string) string {
	const max = 200
	if len(p) > max {
		return p[:max] + "…"
	}
	return p
}
