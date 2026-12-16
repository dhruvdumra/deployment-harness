package guard

import (
	"path/filepath"
	"regexp"
	"strings"
)

// make follows `make TARGET` into the Makefile: the recipes of the targets
// and of their prerequisites are checked as shell commands, after
// substituting simple variables (KUBECTL ?= kubectl). It understands plain
// rules and assignments, not pattern rules, includes or functions; recipes
// it can't see run unchecked, like any compiled program would.
func (s *scope) make(argv []word) {
	dir, file := s.cwd, ""
	var targets []string
	args := values(argv[1:])
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-C" || a == "--directory":
			if i+1 < len(args) {
				dir = s.absFrom(dir, args[i+1])
				i++
			}
		case strings.HasPrefix(a, "--directory="):
			dir = s.absFrom(dir, strings.TrimPrefix(a, "--directory="))
		case strings.HasPrefix(a, "-C") && len(a) > 2:
			dir = s.absFrom(dir, a[2:])
		case a == "-f" || a == "--file" || a == "--makefile":
			if i+1 < len(args) {
				file = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--file="), strings.HasPrefix(a, "--makefile="):
			_, file, _ = strings.Cut(a, "=")
		case strings.HasPrefix(a, "-"), strings.Contains(a, "="):
		default:
			targets = append(targets, a)
		}
	}
	var data []byte
	var err error
	if file != "" {
		data, err = s.a.g.readFile(s.absFrom(dir, file))
	} else {
		for _, name := range []string{"GNUmakefile", "makefile", "Makefile"} {
			if data, err = s.a.g.readFile(filepath.Join(dir, name)); err == nil {
				break
			}
		}
	}
	if err != nil {
		return
	}
	mf := parseMakefile(string(data))
	if len(targets) == 0 && mf.first != "" {
		targets = []string{mf.first}
	}
	for _, t := range targets {
		s.makeTarget(mf, t, dir, 0)
	}
}

func (s *scope) makeTarget(mf *makefile, target, dir string, depth int) {
	key := "make:" + dir + ":" + target
	if depth > 6 || s.a.followed[key] {
		return
	}
	s.a.followed[key] = true
	r, ok := mf.rules[target]
	if !ok {
		return
	}
	for _, p := range r.prereqs {
		s.makeTarget(mf, p, dir, depth+1)
	}
	for _, line := range r.recipe {
		s.a.script(mf.expand(line), dir, s.depth+1, "the make target "+target)
	}
}

func (s *scope) absFrom(dir, p string) string {
	p = nativePath(p)
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(dir, p)
}

type makeRule struct {
	prereqs []string
	recipe  []string
}

type makefile struct {
	vars  map[string]string
	rules map[string]*makeRule
	first string
}

var makeVarRE = regexp.MustCompile(`\$[({]([A-Za-z_][A-Za-z0-9_.-]*)[)}]`)

var makeAssignOps = []string{"::=", ":=", "?=", "+=", "!=", "="}

// splitAssign recognizes `NAME op VALUE` (op one of = := ::= ?= += !=).
func splitAssign(line string) (name, value string, ok bool) {
	eq := strings.IndexByte(line, '=')
	if eq < 0 {
		return "", "", false
	}
	lhs := line[:eq+1]
	for _, op := range makeAssignOps {
		if strings.HasSuffix(lhs, op) {
			lhs = strings.TrimSpace(strings.TrimSuffix(lhs, op))
			break
		}
	}
	lhs = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(lhs, "export "), "override "))
	if lhs == "" || strings.ContainsAny(lhs, ": \t") {
		return "", "", false // a rule, possibly with a target-specific variable
	}
	return lhs, strings.TrimSpace(line[eq+1:]), true
}

func parseMakefile(src string) *makefile {
	mf := &makefile{vars: map[string]string{}, rules: map[string]*makeRule{}}
	src = strings.ReplaceAll(src, "\\\r\n", " ")
	src = strings.ReplaceAll(src, "\\\n", " ")
	var current []*makeRule
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(line, "\t") {
			if current != nil {
				recipe := strings.TrimLeft(strings.TrimSpace(line), "@+-")
				for _, r := range current {
					r.recipe = append(r.recipe, recipe)
				}
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		current = nil
		if name, value, ok := splitAssign(trimmed); ok {
			mf.vars[name] = value
			continue
		}
		colon := strings.IndexByte(trimmed, ':')
		if colon <= 0 || strings.HasPrefix(trimmed[colon:], ":=") {
			continue // a directive (include, ifeq, ...) or something unsupported
		}
		deps := strings.TrimPrefix(trimmed[colon+1:], ":")
		deps, inline, _ := strings.Cut(deps, ";")
		deps, _, _ = strings.Cut(deps, "|")
		if strings.Contains(deps, "=") {
			continue // target-specific variable
		}
		for _, t := range strings.Fields(trimmed[:colon]) {
			if strings.HasPrefix(t, ".") || strings.Contains(t, "%") {
				continue // .PHONY and friends, pattern rules
			}
			r := mf.rules[t]
			if r == nil {
				r = &makeRule{}
				mf.rules[t] = r
			}
			r.prereqs = append(r.prereqs, strings.Fields(deps)...)
			if strings.TrimSpace(inline) != "" {
				r.recipe = append(r.recipe, strings.TrimSpace(inline))
			}
			current = append(current, r)
			if mf.first == "" {
				mf.first = t
			}
		}
	}
	return mf
}

// expand substitutes $(VAR) and ${VAR} with the Makefile's own values (twice,
// for variables defined in terms of others) and turns $$ into $.
func (mf *makefile) expand(line string) string {
	for range 2 {
		line = makeVarRE.ReplaceAllStringFunc(line, func(m string) string {
			name := makeVarRE.FindStringSubmatch(m)[1]
			if v, ok := mf.vars[name]; ok {
				return v
			}
			return m
		})
	}
	return strings.ReplaceAll(line, "$$", "$")
}
