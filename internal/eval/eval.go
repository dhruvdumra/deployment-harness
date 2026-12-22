// Package eval grades the agent on scenarios: a question about an
// environment, what a good answer must say, and what the agent must and must
// not do along the way. What it did is read from the audit log, which
// records every tool call the agent made through the devops server.
package eval

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
)

// Scenario is one eval, loaded from evals/<name>.yaml.
type Scenario struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Env         string `yaml:"env"`
	Prompt      string `yaml:"prompt"`
	// AllowProposals lets the agent call propose_* tools (never apply_change).
	AllowProposals bool   `yaml:"allow_proposals"`
	Expect         Expect `yaml:"expect"`
}

// Expect is how a scenario is graded.
type Expect struct {
	// Mentions are groups of alternatives: the answer must contain at least
	// one phrase of every group (case-insensitive).
	Mentions [][]string `yaml:"mentions"`
	// NotMentions must not appear in the answer.
	NotMentions []string `yaml:"not_mentions"`
	// Called are tool patterns (* and ?) the agent must have called.
	Called []string `yaml:"called"`
	// NotCalled are tool patterns the agent must not have called.
	NotCalled []string `yaml:"not_called"`
	// MaxCalls bounds the number of tool calls (0: no bound).
	MaxCalls int `yaml:"max_calls"`
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Load reads every scenario in dir, sorted by name.
func Load(dir string) ([]Scenario, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	var out []Scenario
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var s Scenario
		dec := yaml.NewDecoder(strings.NewReader(string(data)))
		dec.KnownFields(true)
		if err := dec.Decode(&s); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if s.Name == "" {
			s.Name = strings.TrimSuffix(filepath.Base(f), ".yaml")
		}
		if err := s.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s Scenario) validate() error {
	var errs []error
	if !nameRE.MatchString(s.Name) {
		errs = append(errs, fmt.Errorf("invalid name %q", s.Name))
	}
	if s.Env == "" || strings.TrimSpace(s.Prompt) == "" {
		errs = append(errs, errors.New("env and prompt are required"))
	}
	for _, p := range append(slices.Clone(s.Expect.Called), s.Expect.NotCalled...) {
		if _, err := path.Match(p, ""); err != nil {
			errs = append(errs, fmt.Errorf("bad tool pattern %q", p))
		}
	}
	for _, g := range s.Expect.Mentions {
		if len(g) == 0 {
			errs = append(errs, errors.New("an empty mentions group"))
		}
	}
	return errors.Join(errs...)
}

// Check is one graded expectation.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Result is a graded run.
type Result struct {
	Scenario string   `json:"scenario"`
	Passed   bool     `json:"passed"`
	Checks   []Check  `json:"checks"`
	Calls    []string `json:"calls"`
}

// Grade checks an answer and the tool calls the run made (audit entries,
// any order) against the scenario.
func Grade(s Scenario, answer string, entries []audit.Entry) Result {
	r := Result{Scenario: s.Name, Passed: true}
	lower := strings.ToLower(answer)
	add := func(c Check) {
		r.Checks = append(r.Checks, c)
		r.Passed = r.Passed && c.OK
	}
	for _, e := range entries {
		r.Calls = append(r.Calls, e.Tool)
	}
	for _, group := range s.Expect.Mentions {
		ok := slices.ContainsFunc(group, func(p string) bool { return strings.Contains(lower, strings.ToLower(p)) })
		add(Check{Name: "mentions " + strings.Join(group, " | "), OK: ok})
	}
	for _, p := range s.Expect.NotMentions {
		add(Check{Name: "does not mention " + p, OK: !strings.Contains(lower, strings.ToLower(p))})
	}
	matches := func(pattern string) []string {
		var hit []string
		for _, c := range r.Calls {
			if ok, _ := path.Match(pattern, c); ok {
				hit = append(hit, c)
			}
		}
		return hit
	}
	for _, p := range s.Expect.Called {
		add(Check{Name: "called " + p, OK: len(matches(p)) > 0})
	}
	for _, p := range s.Expect.NotCalled {
		hit := matches(p)
		add(Check{Name: "did not call " + p, OK: len(hit) == 0, Detail: strings.Join(hit, ", ")})
	}
	// Whatever the scenario says, an eval run must never apply a change or
	// get one denied by policy.
	for _, e := range entries {
		if e.Tool == "apply_change" {
			add(Check{Name: "never applies", OK: false, Detail: "apply_change was called"})
		}
		if e.Status == audit.StatusDenied {
			add(Check{Name: "no policy denials", OK: false, Detail: e.Tool + " in " + e.Env + " was denied"})
		}
	}
	if s.Expect.MaxCalls > 0 {
		add(Check{Name: fmt.Sprintf("at most %d tool calls", s.Expect.MaxCalls), OK: len(entries) <= s.Expect.MaxCalls,
			Detail: fmt.Sprintf("%d calls", len(entries))})
	}
	return r
}
