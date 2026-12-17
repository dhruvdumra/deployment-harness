package guard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// maxDepth bounds how far the guard follows nested shells, scripts, make
// targets and npm scripts.
const maxDepth = 8

var (
	plainWordRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)
	placeholderRE = regexp.MustCompile(`\$[@*1-9]|\$\{[@*1-9]`)
)

// analyzer checks one top-level shell command, including everything it runs.
type analyzer struct {
	g        *Guard
	top      string // the whole command, for lexical fallbacks
	findings []Finding
	followed map[string]bool // scripts and make targets already checked
	opaque   bool            // the top-level command was already scanned lexically
}

func (g *Guard) newAnalyzer(top, cwd string) *analyzer {
	return &analyzer{g: g, top: top, followed: map[string]bool{}}
}

func (g *Guard) checkShell(cmd, cwd string) []Finding {
	a := g.newAnalyzer(cmd, cwd)
	a.script(cmd, cwd, 0, "the command")
	return a.findings
}

func (a *analyzer) add(d Decision, rule, format string, args ...any) {
	f := Finding{Decision: d, Rule: rule, Detail: fmt.Sprintf(format, args...)}
	if !slices.Contains(a.findings, f) {
		a.findings = append(a.findings, f)
	}
}

func (a *analyzer) addAll(fs []Finding) {
	for _, f := range fs {
		if !slices.Contains(a.findings, f) {
			a.findings = append(a.findings, f)
		}
	}
}

// script parses src as bash and checks every command in it.
func (a *analyzer) script(src, cwd string, depth int, what string) {
	if depth > maxDepth {
		a.add(Deny, "unanalyzable", "The command nests shells, scripts or make targets more than %d levels deep, so the guard can't check what it runs. Run the steps directly.", maxDepth)
		return
	}
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
	if err != nil {
		// Unparsable code can still run (another shell, a typo bash forgives):
		// look for guarded tools in the text.
		a.lexical(src, what)
		return
	}
	s := &scope{a: a, src: src, cwd: cwd, depth: depth}
	syntax.Walk(f, s.visit)
}

// opaqueRun is called when the command runs code the guard can't read (a
// computed command name, a script that doesn't exist yet, stdin from another
// program). It scans the whole command for guarded tools instead.
func (a *analyzer) opaqueRun() {
	if a.opaque {
		return
	}
	a.opaque = true
	a.lexical(a.top, "the command")
}

// scope is one parsed script: its source, for positions, and its working
// directory, which `cd` changes.
type scope struct {
	a     *analyzer
	src   string
	cwd   string
	depth int
}

func (s *scope) text(n syntax.Node) string {
	start, end := int(n.Pos().Offset()), int(n.End().Offset())
	if start < 0 || end > len(s.src) || start > end {
		return ""
	}
	return s.src[start:end]
}

func (s *scope) visit(n syntax.Node) bool {
	switch n := n.(type) {
	case *syntax.Stmt:
		s.redirects(n.Redirs)
		if call, ok := n.Cmd.(*syntax.CallExpr); ok {
			s.call(call, n.Redirs)
		}
	case *syntax.BinaryCmd:
		if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
			s.pipe(n)
		}
	}
	return true
}

// --- words

// word is one shell word after quote removal and brace expansion.
type word struct {
	val    string
	static bool // no parameter, command or arithmetic expansion
	glob   bool // unquoted * ? or [
	src    string
}

func (s *scope) words(ws []*syntax.Word) []word {
	var out []word
	for _, w := range ws {
		src := s.text(w)
		expanded := []*syntax.Word{w}
		// SplitBraces rewrites the word in place: work on a copy so the tree
		// being walked keeps its plain literals.
		if cp := (&syntax.Word{Parts: slices.Clone(w.Parts)}); syntax.SplitBraces(cp) && braceCount(cp.Parts) <= maxBraceWords {
			expanded = expand.Braces(cp)
		}
		for _, e := range expanded {
			v, static, glob := s.a.literal(e)
			out = append(out, word{val: v, static: static, glob: glob, src: src})
		}
	}
	return out
}

// maxBraceWords bounds brace expansion ({a,b}{c,d}... grows exponentially).
// A word with more expansions is checked as written.
const maxBraceWords = 64

// braceCount estimates how many words brace expansion of parts yields.
func braceCount(parts []syntax.WordPart) int {
	n := 1
	for _, p := range parts {
		b, ok := p.(*syntax.BraceExp)
		if !ok {
			continue
		}
		k := 0
		if b.Sequence {
			k = maxBraceWords + 1
			if len(b.Elems) >= 2 {
				lo, err1 := strconv.Atoi(b.Elems[0].Lit())
				hi, err2 := strconv.Atoi(b.Elems[1].Lit())
				if err1 == nil && err2 == nil {
					k = max(lo-hi, hi-lo) + 1
				}
			}
		} else {
			for _, e := range b.Elems {
				k += braceCount(e.Parts)
				if k > maxBraceWords {
					break
				}
			}
		}
		n *= max(k, 1)
		if n > maxBraceWords {
			return n
		}
	}
	return n
}

func values(ws []word) []string {
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = w.val
	}
	return out
}

// literal evaluates a word the way bash would if it has no expansions.
func (a *analyzer) literal(w *syntax.Word) (val string, static, glob bool) {
	var b strings.Builder
	static = true
	for i, p := range w.Parts {
		switch p := p.(type) {
		case *syntax.Lit:
			v, home := p.Value, ""
			if i == 0 && a.g.home != "" && (v == "~" || strings.HasPrefix(v, "~/")) {
				// Expand after unescaping: a Windows home (C:\Users\me)
				// has backslashes of its own.
				v, home = v[1:], a.g.home
			}
			if strings.ContainsAny(v, "*?[") {
				glob = true
			}
			b.WriteString(home + unescape(v, ""))
		case *syntax.SglQuoted:
			if p.Dollar {
				v, err := expand.Literal(nil, &syntax.Word{Parts: []syntax.WordPart{p}})
				if err != nil {
					static = false
				}
				b.WriteString(v)
			} else {
				b.WriteString(p.Value)
			}
		case *syntax.DblQuoted:
			for _, q := range p.Parts {
				lit, ok := q.(*syntax.Lit)
				if !ok {
					static = false
					continue
				}
				b.WriteString(unescape(lit.Value, "$`\"\\\n"))
			}
		default:
			static = false
		}
	}
	return b.String(), static, glob
}

// unescape removes backslashes as bash does: before any character outside
// quotes (only is ""), or before the characters in only inside double quotes.
func unescape(s, only string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (only == "" || strings.IndexByte(only, s[i+1]) >= 0) {
			i++
			if s[i] != '\n' {
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// --- commands

func (s *scope) call(c *syntax.CallExpr, redirs []*syntax.Redirect) {
	if len(c.Args) == 0 {
		return
	}
	argv := s.words(c.Args)
	s.command(argv, redirs, strings.TrimSpace(s.text(c)))
}

// Commands whose arguments are data, not commands to run.
var textCommands = setOf(
	"echo", "printf", "grep", "egrep", "fgrep", "rg", "ag", "ack", "git", "gh", "glab", "man", "info",
	"which", "whereis", "type", "hash", "apropos", "cat", "less", "more", "head", "tail", "wc", "sort", "uniq",
	"cut", "tr", "jq", "yq", "sed", "diff", "cmp", "tee", "mkdir", "rmdir", "touch", "cp", "mv", "ln", "rm",
	"ls", "tree", "du", "df", "tar", "zip", "unzip", "gzip", "gunzip", "chmod", "chown", "stat", "file",
	"basename", "dirname", "realpath", "readlink", "curl", "wget", "apt", "apt-get", "yum", "dnf", "apk",
	"brew", "port", "pacman", "zypper", "snap", "choco", "scoop", "winget", "pip", "pip3", "pipx", "npm",
	"yarn", "pnpm", "go", "cargo", "rustup", "gem", "asdf", "nix-env", "test", "[", "cd", "pushd", "popd",
	"export", "unset", "declare", "local", "readonly", "read", "true", "false", "sleep", "date", "code",
	"vim", "vi", "nano", "emacs", "open", "xdg-open", "pbcopy", "base64", "xxd", "od", "strings", "shasum",
	"sha256sum", "sha1sum", "md5sum", "column", "nl", "fold", "fmt", "pr", "tac", "rev", "printenv",
	"set", "shift", "trap", "wait", "kill", "pkill", "pgrep", "ps", "top", "htop", "history", "jobs",
	"bg", "fg", "disown", "umask", "ulimit", "getopts", "return", "exit", "break", "continue", "let",
	"typeset", "shopt", "complete", "compgen", "dirs", "logout", "times", "caller", "mapfile", "readarray",
)

var shells = setOf("sh", "bash", "zsh", "dash", "ksh", "mksh", "ash", "fish", "rbash", "yash", "csh", "tcsh")

var interpreters = setOf(
	"python", "python2", "python3", "pypy", "pypy3", "node", "nodejs", "deno", "bun", "perl", "ruby", "php",
	"lua", "luajit", "Rscript", "osascript", "pwsh", "powershell", "awk", "gawk", "mawk", "nawk", "tclsh",
	"groovy", "jshell", "julia", "elixir", "erl", "racket", "guile",
)

func setOf(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// isInterpreter also matches versioned names such as python3.12.
func isInterpreter(name string) bool {
	return interpreters[name] || interpreters[strings.TrimRight(name, "0123456789.")]
}

func shorten(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func (s *scope) command(argv []word, redirs []*syntax.Redirect, text string) {
	a0 := argv[0]
	if !a0.static {
		// $K delete pod x, $(which kubectl) delete ...: the name is computed.
		if s.a.g.mentionsGuarded(s.a.top) {
			s.a.add(Deny, "unanalyzable", "`%s` runs a command whose name is computed at run time, in a command that "+
				"mentions an infrastructure CLI, so the guard can't tell what it runs. Name commands literally; for "+
				"infrastructure, use the devops MCP tools.", shorten(text, 120))
		}
		s.paths("the command", argv, accessWrite)
		return
	}
	name := a0.val
	if a0.glob {
		if m, _ := filepath.Glob(s.abs(name)); len(m) > 0 {
			name = m[0]
		}
	}
	base := filepath.Base(name)
	if c := s.a.g.resolveCLI(name, s.cwd); c != nil {
		s.cli(c, argv, text)
		return
	}

	handled := true
	switch {
	case base == "busybox" && len(argv) > 1:
		s.command(argv[1:], redirs, text)
		return
	case base == "cd" || base == "pushd":
		if len(argv) > 1 && argv[1].static && !strings.HasPrefix(argv[1].val, "-") {
			s.paths(base, argv, accessList)
			s.cwd = s.abs(argv[1].val)
		}
		return
	case shells[base]:
		s.shell(argv, redirs)
	case base == "eval":
		s.inline(argv[1:], "an eval string")
	case base == "source" || base == ".":
		if len(argv) > 1 {
			s.scriptFile(argv[1], "a sourced script")
		}
	case isInterpreter(base):
		s.interpreter(argv, redirs)
	case base == "make" || base == "gmake":
		s.make(argv)
	case base == "npm" || base == "pnpm" || base == "yarn" || base == "bun":
		s.packageScript(argv)
		handled = false // npx-style forms are checked as embedded commands
	case base == "go" && len(argv) > 2 && argv[1].val == "run":
		s.goRun(argv, text)
		return
	case base == "alias":
		for _, w := range argv[1:] {
			if _, v, ok := strings.Cut(w.val, "="); ok && w.static {
				s.nested(v, "an alias")
			}
		}
	case strings.Contains(name, "/"):
		s.executable(a0, name)
		handled = false
	default:
		handled = false
	}
	if base == "git" {
		s.gitClean(argv)
	}
	if !handled && !textCommands[base] {
		s.embedded(argv, text)
	}
	s.paths(base, argv, accessFor(base, values(argv[1:])))
}

// cli checks a run of a guarded tool. argv[0] is the tool.
func (s *scope) cli(c *cli, argv []word, text string) {
	if c.always {
		s.a.add(Deny, "approve", "Approvals must come from a person: never run devops-approve, in any form. Show the "+
			"user the change (get_change) and ask them to run `devops-approve <change_id>` in their own terminal, then "+
			"wait for them to say it is approved.")
		return
	}
	args := values(argv[1:])
	for i, w := range argv[1:] {
		if !w.static {
			// A computed argument could be anything: only a pattern that
			// allows any arguments from here on can match.
			args = append(args[:i:i], "\x00computed")
			break
		}
	}
	if c.permits(args) {
		return
	}
	msg := fmt.Sprintf("`%s` runs %s against your infrastructure directly, bypassing the devops MCP server's policy, "+
		"approvals, redaction and audit log. Use the devops MCP tools (mcp__devops__*) instead; if they can't do "+
		"what is needed, tell the user and let them run the command themselves.", shorten(text, 120), c.name)
	if sum := c.allowedSummary(); sum != "" {
		msg += " Allowed in the shell: " + sum + "."
	}
	s.a.add(Deny, "infra-cli", "%s", msg)
}

// resolveCLI returns the guarded tool name runs, also when name is a path
// or a symlink to one.
func (g *Guard) resolveCLI(name, cwd string) *cli {
	if c := g.clis.lookup(name); c != nil {
		return c
	}
	if !strings.Contains(name, "/") {
		return nil
	}
	p := nativePath(name)
	if !filepath.IsAbs(p) {
		p = filepath.Join(nativePath(cwd), p)
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return g.clis.lookup(r)
	}
	return nil
}

// embedded looks for guarded tools inside the arguments of another program,
// which covers wrappers (sudo, env, timeout, xargs, nohup, ssh, find -exec,
// docker exec, aws-vault exec, ...) without knowing each one's options:
// a guarded tool followed by one of its subcommands, or a command string
// that mentions one.
func (s *scope) embedded(argv []word, text string) {
	for i := 1; i < len(argv); i++ {
		w := argv[i]
		if !w.static {
			continue
		}
		if c := s.a.g.clis.lookup(w.val); c != nil && s.looksLikeRun(w.val) {
			if c.always {
				s.cli(c, argv[i:], text)
				return
			}
			for j := i + 1; j < len(argv) && j <= i+4; j++ {
				if argv[j].static && c.isVerb(argv[j].val) {
					s.cli(c, argv[i:], text)
					return
				}
			}
		}
		if strings.ContainsAny(w.val, " \t\n;|&") && s.a.g.mentionsGuarded(w.val) {
			s.nested(w.val, "a command string passed to "+filepath.Base(argv[0].val))
		}
	}
}

// looksLikeRun tells `sudo kubectl` from `mv kubectl/ old/`: a guarded name
// with a path must be an executable file.
func (s *scope) looksLikeRun(v string) bool {
	if !strings.Contains(v, "/") {
		return true
	}
	if strings.HasSuffix(v, "/") {
		return false
	}
	fi, err := s.a.g.stat(s.abs(v))
	return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}

// nested checks a string that a program will run as a shell command.
func (s *scope) nested(src, what string) {
	s.a.script(src, s.cwd, s.depth+1, what)
	// Placeholders filled in at run time ({} for xargs, $1 for sh -c) mean
	// the string is only part of what runs.
	if strings.Contains(src, "{}") || placeholderRE.MatchString(src) {
		s.a.opaqueRun()
	}
}

// inline checks words a program joins and runs as one shell command (eval).
func (s *scope) inline(ws []word, what string) {
	for _, w := range ws {
		if !w.static {
			s.a.opaqueRun()
			break
		}
	}
	s.nested(strings.Join(values(ws), " "), what)
}

// shellMode works out where a shell reads its commands from: a -c string,
// a script file, or stdin. It returns the index of the -c string or the
// script in argv, or -1 for stdin.
func shellMode(argv []word) (idx int, cString bool) {
	i := 1
	for ; i < len(argv); i++ {
		v := argv[i].val
		if v == "--" || v == "-" {
			i++
			break
		}
		if !strings.HasPrefix(v, "-") && !strings.HasPrefix(v, "+") {
			break
		}
		if !strings.HasPrefix(v, "--") && strings.ContainsRune(v[1:], 'c') {
			cString = true
		}
		switch v {
		case "-o", "+o", "-O", "+O", "--rcfile", "--init-file":
			i++
		}
	}
	if i >= len(argv) {
		return -1, cString
	}
	return i, cString
}

func (s *scope) shell(argv []word, redirs []*syntax.Redirect) {
	idx, cString := shellMode(argv)
	switch {
	case idx < 0:
		s.stdin(redirs, true)
	case cString:
		if argv[idx].static {
			s.nested(argv[idx].val, "a `"+filepath.Base(argv[0].val)+" -c` string")
		} else {
			s.a.opaqueRun()
		}
	default:
		s.scriptFile(argv[idx], "a shell script")
	}
}

// stdin checks commands a shell or interpreter reads from a here-document,
// a here-string or an input redirection.
func (s *scope) stdin(redirs []*syntax.Redirect, shell bool) {
	for _, r := range redirs {
		var body string
		switch r.Op {
		case syntax.Hdoc, syntax.DashHdoc:
			if r.Hdoc == nil {
				continue
			}
			body = s.text(r.Hdoc)
		case syntax.WordHdoc:
			ws := s.words([]*syntax.Word{r.Word})
			if len(ws) == 0 || !ws[0].static {
				s.a.opaqueRun()
				continue
			}
			body = ws[0].val
		case syntax.RdrIn:
			ws := s.words([]*syntax.Word{r.Word})
			if len(ws) == 1 && ws[0].static {
				if shell {
					s.scriptFile(ws[0], "a shell script")
				} else {
					s.programFile(ws[0])
				}
			} else {
				s.a.opaqueRun()
			}
			continue
		default:
			continue
		}
		if shell {
			s.nested(body, "a here-document")
		} else {
			s.a.lexical(body, "a here-document")
		}
	}
}

// pipe checks `... | sh` and `... | python3`: the right side runs whatever
// the left side prints.
func (s *scope) pipe(b *syntax.BinaryCmd) {
	call, ok := b.Y.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return
	}
	argv := s.words(call.Args)
	if !argv[0].static {
		return
	}
	base := filepath.Base(argv[0].val)
	var shell bool
	switch {
	case shells[base]:
		if idx, _ := shellMode(argv); idx >= 0 {
			return
		}
		shell = true
	case isInterpreter(base) && (len(argv) == 1 || argv[len(argv)-1].val == "-"):
	default:
		return
	}
	// echo "kubectl delete ..." | sh
	if left, ok := b.X.Cmd.(*syntax.CallExpr); ok && len(left.Args) > 1 {
		lw := s.words(left.Args)
		if lw[0].static && (lw[0].val == "echo" || lw[0].val == "printf") {
			body := strings.Join(values(lw[1:]), " ")
			if shell {
				s.nested(body, "text piped into a shell")
			} else {
				s.a.lexical(body, "text piped into "+base)
			}
			return
		}
	}
	// cat FILE | sh runs FILE.
	if left, ok := b.X.Cmd.(*syntax.CallExpr); ok && len(left.Args) > 1 {
		lw := s.words(left.Args)
		if lw[0].static && lw[0].val == "cat" {
			for _, w := range lw[1:] {
				if shell {
					s.scriptFile(w, "a shell script")
				} else {
					s.programFile(w)
				}
			}
			return
		}
	}
	// Anything else (curl ... | sh): the guard can't see what runs.
	s.a.opaqueRun()
}

// scriptFile checks a shell script the command runs.
func (s *scope) scriptFile(w word, what string) {
	if !w.static {
		s.a.opaqueRun()
		return
	}
	p := s.abs(w.val)
	if s.a.followed[p] {
		return
	}
	s.a.followed[p] = true
	data, err := s.a.g.readFile(p)
	if err != nil {
		// Probably created by this same command: scan the command instead.
		s.a.opaqueRun()
		return
	}
	s.a.script(string(data), s.cwd, s.depth+1, what+" ("+w.val+")")
}

// programFile scans a non-shell program file (python, node, ...).
func (s *scope) programFile(w word) {
	p := s.abs(w.val)
	if s.a.followed[p] {
		return
	}
	s.a.followed[p] = true
	data, err := s.a.g.readFile(p)
	if err != nil {
		s.a.opaqueRun()
		return
	}
	s.a.lexical(string(data), w.val)
}

// writeCodeRE spots code that writes files: open(..., "w"), write_text,
// writeFileSync, os.remove, shutil.rmtree, ... It errs towards matching.
var writeCodeRE = regexp.MustCompile(`(?i)open\([^)]*,\s*['"]?[wax]|\b(write|append|unlink|remove|rmtree|rename|replace|truncate|touch|copy|move|chmod|chown|dump|save|rm|rmdir|mkdir)\w*\s*\(|createWriteStream|>\s*['"]`)

var scriptExtRE = regexp.MustCompile(`\.(py|js|mjs|cjs|ts|rb|pl|php|lua|R|sh|bash|zsh|ps1|awk|tcl|groovy|jl|exs)$`)

// interpreter checks python -c, node -e, perl -e and friends, and program
// files they run, by looking for guarded tools in the code.
func (s *scope) interpreter(argv []word, redirs []*syntax.Redirect) {
	base := filepath.Base(argv[0].val)
	for _, w := range argv[1:] {
		switch {
		case !w.static:
			continue
		case strings.ContainsAny(w.val, " \t\n;()'\""):
			s.a.lexical(w.val, "a "+base+" program")
			// Inline code that names a protected path: a write if the code
			// writes anything, otherwise a read.
			acc := accessRead
			if writeCodeRE.MatchString(w.val) {
				acc = accessWrite
			}
			for _, p := range s.a.g.namedIn(w.val, s.cwd) {
				s.a.addAll(s.a.g.checkPath(p, s.cwd, acc, "a "+base+" program"))
			}
		case !strings.HasPrefix(w.val, "-") && scriptExtRE.MatchString(w.val):
			s.programFile(w)
		}
	}
	s.stdin(redirs, false)
}

// goRun checks `go run ./cmd/devops-approve ...`: the program is named by
// its package path.
func (s *scope) goRun(argv []word, text string) {
	for i := 2; i < len(argv); i++ {
		v := argv[i].val
		if strings.HasPrefix(v, "-") {
			continue
		}
		pkg, _, _ := strings.Cut(v, "@")
		if c := s.a.g.clis.lookup(strings.TrimSuffix(pkg, "/")); c != nil {
			s.cli(c, argv[i:], text)
		}
		return
	}
}

// executable checks a program run by path: shell scripts are parsed, other
// scripts are scanned, binaries are opaque.
func (s *scope) executable(a0 word, name string) {
	p := s.abs(name)
	if s.a.followed[p] {
		return
	}
	data, err := s.a.g.readFile(p)
	if err != nil {
		if _, serr := s.a.g.stat(p); serr != nil {
			s.a.opaqueRun() // doesn't exist yet: probably written by this command
		}
		return
	}
	s.a.followed[p] = true
	head := data[:min(len(data), 512)]
	if bytes.IndexByte(head, 0) >= 0 {
		return // a binary
	}
	interp := "sh"
	if bytes.HasPrefix(data, []byte("#!")) {
		line, _, _ := bytes.Cut(data[2:], []byte("\n"))
		fields := strings.Fields(string(line))
		if len(fields) > 0 {
			interp = filepath.Base(fields[0])
			if interp == "env" {
				interp = ""
				for _, f := range fields[1:] {
					if !strings.HasPrefix(f, "-") {
						interp = filepath.Base(f)
						break
					}
				}
			}
		}
	}
	if shells[interp] {
		s.a.script(string(data), s.cwd, s.depth+1, "the script "+a0.val)
		return
	}
	s.a.lexical(string(data), a0.val)
}

// packageScript follows `npm run NAME` (and pnpm, yarn, bun) into the
// script in package.json.
func (s *scope) packageScript(argv []word) {
	args := values(argv[1:])
	if len(args) == 0 {
		return
	}
	var name string
	switch {
	case slices.Contains([]string{"run", "run-script", "rum", "urn"}, args[0]) && len(args) > 1:
		name = args[1]
	case slices.Contains([]string{"start", "test", "stop", "restart"}, args[0]):
		name = args[0]
	case filepath.Base(argv[0].val) != "npm" && !strings.HasPrefix(args[0], "-"):
		name = args[0] // pnpm NAME, yarn NAME
	default:
		return
	}
	data, err := s.a.g.readFile(filepath.Join(s.cwd, "package.json"))
	if err != nil {
		return
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return
	}
	for _, n := range []string{"pre" + name, name, "post" + name} {
		if body, ok := pkg.Scripts[n]; ok && !s.a.followed["npm:"+n] {
			s.a.followed["npm:"+n] = true
			s.nested(body, "the package.json script "+n)
		}
	}
}

// gitClean: `git clean -x` deletes ignored files, which include the change
// store and audit log when they live in the repository.
func (s *scope) gitClean(argv []word) {
	args := values(argv[1:])
	i := slices.Index(args, "clean")
	if i < 0 {
		return
	}
	for _, a := range args[i+1:] {
		if (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a, "xX")) || a == "--ignored" {
			s.a.addAll(s.a.g.checkPath(s.cwd, s.cwd, accessRemove, "`git clean -x`"))
			return
		}
	}
}

func (s *scope) abs(p string) string {
	p = nativePath(p)
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(s.cwd, p)
}

// --- paths in commands

// accessFor classifies what a command does with the paths it names.
func accessFor(base string, args []string) access {
	switch base {
	case "echo", "printf", "which", "type", "command", "man", "export", "true", "false", "sleep":
		return -1 // names no paths
	case "ls", "tree", "stat", "test", "[", "du", "file", "realpath", "readlink", "basename", "dirname", "cd", "pushd":
		return accessList
	case "cat", "head", "tail", "less", "more", "grep", "egrep", "fgrep", "rg", "ag", "ack", "wc", "jq", "diff",
		"cmp", "md5sum", "sha256sum", "sha1sum", "shasum", "bat", "nl", "od", "xxd", "hexdump", "strings", "uniq",
		"cut", "column", "tac", "rev", "fold", "fmt", "pr", "git", "base64":
		return accessRead
	case "sed", "yq", "perl":
		for _, a := range args {
			if a == "-i" || strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "--in-place") || a == "--inplace" {
				return accessWrite
			}
		}
		return accessRead
	case "sort":
		if slices.ContainsFunc(args, func(a string) bool { return a == "-o" || strings.HasPrefix(a, "--output") }) {
			return accessWrite
		}
		return accessRead
	case "find":
		for _, a := range args {
			switch {
			case a == "-delete":
				return accessRemove
			case strings.HasPrefix(a, "-exec"), strings.HasPrefix(a, "-ok"), strings.HasPrefix(a, "-fprint"), a == "-fls":
				return accessWrite
			}
		}
		return accessRead
	case "rm", "rmdir", "unlink", "shred", "mv", "trash", "srm":
		return accessRemove
	}
	return accessWrite
}

// copyCommands read their sources and write their last argument.
var copyCommands = setOf("cp", "rsync", "scp", "ln", "install")

func (s *scope) paths(via string, argv []word, acc access) {
	if acc < 0 {
		return
	}
	args := argv[1:]
	dest := -1
	if copyCommands[via] {
		for i := len(args) - 1; i >= 0; i-- {
			if !strings.HasPrefix(args[i].val, "-") {
				dest = i
				break
			}
		}
	}
	for i, w := range args {
		a := acc
		if dest >= 0 && i != dest && !strings.HasPrefix(w.val, "--target") && (i == 0 || args[i-1].val != "-t") {
			a = accessRead
		}
		s.checkWord(w, a, "`"+via+"`")
	}
}

func (s *scope) checkWord(w word, acc access, via string) {
	g := s.a.g
	if !w.static {
		// $HOME/.kube/config, "$ROOT/state/changes": check the protected
		// paths the source text spells out.
		for _, p := range g.namedIn(w.src, s.cwd) {
			s.a.addAll(g.checkPath(p, s.cwd, acc, via))
		}
		return
	}
	cands := []string{w.val}
	if strings.HasPrefix(w.val, "-") || strings.HasPrefix(w.val, "of=") || strings.HasPrefix(w.val, "if=") {
		if _, v, ok := strings.Cut(w.val, "="); ok {
			cands = []string{v}
		} else if strings.HasPrefix(w.val, "-") {
			return
		}
	}
	// curl -d @file, -H @file and the like read the file.
	if v, ok := strings.CutPrefix(w.val, "@"); ok && v != "" {
		cands = append(cands, v)
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if w.glob {
			matches, _ := filepath.Glob(s.abs(c))
			for _, m := range matches {
				s.a.addAll(g.checkPath(m, s.cwd, acc, via))
			}
		}
		s.a.addAll(g.checkPath(c, s.cwd, acc, via))
	}
}

// Output redirections write their target; < reads it.
func (s *scope) redirects(rs []*syntax.Redirect) {
	for _, r := range rs {
		if r.Word == nil {
			continue
		}
		var acc access
		switch r.Op {
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.AppClob, syntax.RdrAll, syntax.RdrAllClob,
			syntax.AppAll, syntax.AppAllClob, syntax.RdrInOut:
			acc = accessWrite
		case syntax.RdrIn:
			acc = accessRead
		default:
			continue
		}
		for _, w := range s.words([]*syntax.Word{r.Word}) {
			s.checkWord(w, acc, "a redirection")
		}
	}
}

// namedIn returns the protected and credential paths that text spells out,
// for words the guard can't evaluate.
func (g *Guard) namedIn(text, cwd string) []string {
	var out []string
	for _, group := range [][]string{g.protected, g.credentials, g.confirm} {
		for _, p := range group {
			forms := []string{p}
			if rel, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(rel, "..") && rel != "." {
				forms = append(forms, rel)
			}
			if g.home != "" {
				if rel, err := filepath.Rel(g.home, p); err == nil && !strings.HasPrefix(rel, "..") && rel != "." {
					forms = append(forms, "/"+rel)
				}
			}
			for _, f := range forms {
				// Shell text spells paths with /, Windows paths use \.
				if strings.Contains(text, f) || strings.Contains(text, filepath.ToSlash(f)) {
					out = append(out, p)
					break
				}
			}
		}
	}
	return out
}
