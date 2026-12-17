// Package policy decides whether a tool call may run in an environment.
//
// Every tool has a risk (read, write or destructive) and every environment an
// autonomy level (high, medium or low). policy.yaml maps each autonomy level
// and risk to an effect: allow, needs_approval or deny. deny_always rules deny
// matching calls in every environment, whatever the autonomy.
package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Risk classifies what a tool can do.
type Risk string

const (
	// RiskNone marks tools that are not checked against an environment's
	// policy: change management (list, get, apply, cancel changes) and the
	// audit log. apply_change enforces the policy of the change it applies.
	RiskNone        Risk = ""
	RiskRead        Risk = "read"
	RiskWrite       Risk = "write"
	RiskDestructive Risk = "destructive"
)

// Risks lists the policy-checked risks from least to most dangerous.
var Risks = []Risk{RiskRead, RiskWrite, RiskDestructive}

func (r Risk) rank() int {
	switch r {
	case RiskRead:
		return 1
	case RiskWrite:
		return 2
	case RiskDestructive:
		return 3
	}
	return 0
}

// Max returns the more dangerous of a and b.
func Max(a, b Risk) Risk {
	if b.rank() > a.rank() {
		return b
	}
	return a
}

func (r Risk) valid() bool { return r.rank() > 0 }

// Effect is what the policy says about a call.
type Effect string

const (
	Allow         Effect = "allow"
	NeedsApproval Effect = "needs_approval"
	Deny          Effect = "deny"
)

func (e Effect) rank() int {
	switch e {
	case Allow:
		return 1
	case NeedsApproval:
		return 2
	case Deny:
		return 3
	}
	return 0
}

// Rule is the effect for each risk at one autonomy level.
type Rule struct {
	Read        Effect `yaml:"read"`
	Write       Effect `yaml:"write"`
	Destructive Effect `yaml:"destructive"`
}

// Effect returns the rule's effect for risk.
func (r Rule) Effect(risk Risk) Effect {
	switch risk {
	case RiskRead:
		return r.Read
	case RiskWrite:
		return r.Write
	case RiskDestructive:
		return r.Destructive
	}
	return Deny
}

// DenyRule denies every call it matches, in every environment. All the
// selectors that are set must match; patterns may use * and ?.
type DenyRule struct {
	Env          string `yaml:"env"`
	Tool         string `yaml:"tool"`
	Namespace    string `yaml:"namespace"`
	ResourceKind string `yaml:"resource_kind"`
	Name         string `yaml:"name"`
	// Risks the rule applies to; default write and destructive, so reads of
	// the matched resources stay possible unless read is listed.
	Risks []Risk `yaml:"risks"`
	// Reason is shown to the agent and the approver when the rule matches.
	Reason string `yaml:"reason"`
}

func (d DenyRule) appliesTo(risk Risk) bool {
	if len(d.Risks) == 0 {
		return risk == RiskWrite || risk == RiskDestructive
	}
	return slices.Contains(d.Risks, risk)
}

func (d DenyRule) matches(r Request, risk Risk) bool {
	if !d.appliesTo(risk) {
		return false
	}
	return glob(d.Env, r.Env) && glob(d.Tool, r.Tool) && glob(d.Namespace, r.Namespace) &&
		glob(d.Name, r.Name) && kindMatches(d.ResourceKind, r.Kind)
}

// String describes the rule's selectors, e.g. `namespace "kube-system"`.
func (d DenyRule) String() string {
	var parts []string
	for _, s := range [][2]string{
		{"env", d.Env}, {"tool", d.Tool}, {"namespace", d.Namespace},
		{"kind", d.ResourceKind}, {"name", d.Name},
	} {
		if s[1] != "" {
			parts = append(parts, fmt.Sprintf("%s %q", s[0], s[1]))
		}
	}
	return strings.Join(parts, ", ")
}

// glob reports whether value matches pattern; an empty pattern matches
// anything. * also matches across /, so a deny rule for "infra/*" covers
// "infra/envs/prod": for a deny rule, matching more is the safe direction.
func glob(pattern, value string) bool {
	if pattern == "" {
		return true
	}
	const sep = "\x1f" // stands in for / so path.Match's * can cross it
	ok, _ := path.Match(strings.ReplaceAll(pattern, "/", sep), strings.ReplaceAll(value, "/", sep))
	return ok
}

// kindMatches compares Kubernetes kinds case-insensitively, singular or
// plural, with or without an API group: "Secret", "secrets" and "secrets.v1"
// all match each other. It errs towards matching, which for a deny rule is
// the safe direction.
func kindMatches(pattern, kind string) bool {
	if pattern == "" {
		return true
	}
	if kind == "" {
		return false
	}
	kind, _, _ = strings.Cut(kind, ".")
	for _, p := range kindForms(pattern) {
		for _, k := range kindForms(kind) {
			if glob(p, k) {
				return true
			}
		}
	}
	return false
}

// kindForms returns s lowercased in its plausible singular and plural forms.
func kindForms(s string) []string {
	s = strings.ToLower(s)
	forms := []string{s, s + "s", s + "es"}
	if base, ok := strings.CutSuffix(s, "y"); ok {
		forms = append(forms, base+"ies")
	}
	if base, ok := strings.CutSuffix(s, "ies"); ok {
		forms = append(forms, base+"y")
	}
	if base, ok := strings.CutSuffix(s, "es"); ok {
		forms = append(forms, base)
	}
	if base, ok := strings.CutSuffix(s, "s"); ok {
		forms = append(forms, base)
	}
	return forms
}

// Policy is a parsed policy.yaml.
type Policy struct {
	RiskLevels map[Risk][]string `yaml:"risk_levels"`
	Rules      map[string]Rule   `yaml:"rules"`
	DenyAlways []DenyRule        `yaml:"deny_always"`
	// ChangeTTL is how long a proposed change stays valid.
	ChangeTTL time.Duration `yaml:"change_ttl"`

	// Path is the file the policy was loaded from; empty for the built-in default.
	Path string `yaml:"-"`
}

// Autonomy levels, as in config.yaml.
var Autonomies = []string{"high", "medium", "low"}

// DefaultChangeTTL is used when policy.yaml doesn't set change_ttl.
const DefaultChangeTTL = 15 * time.Minute

func defaultRules() map[string]Rule {
	return map[string]Rule{
		"high":   {Read: Allow, Write: Allow, Destructive: NeedsApproval},
		"medium": {Read: Allow, Write: NeedsApproval, Destructive: NeedsApproval},
		"low":    {Read: Allow, Write: NeedsApproval, Destructive: Deny},
	}
}

// Default returns the built-in policy, used when there is no policy.yaml.
// config/policy.yaml in the repository spells out the same rules.
func Default() *Policy {
	return &Policy{
		RiskLevels: map[Risk][]string{},
		Rules:      defaultRules(),
		DenyAlways: []DenyRule{
			{Namespace: "kube-system", Reason: "system namespaces are never changed by the agent"},
			{Namespace: "kube-public", Reason: "system namespaces are never changed by the agent"},
			{Namespace: "kube-node-lease", Reason: "system namespaces are never changed by the agent"},
			{ResourceKind: "Secret", Reason: "Secrets are never changed by the agent"},
		},
		ChangeTTL: DefaultChangeTTL,
	}
}

// Load reads the policy at path. With required false, a missing file yields
// the built-in default; with required true it is an error.
func Load(path string, required bool) (*Policy, error) {
	if path == "" {
		return Default(), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !required {
			return Default(), nil
		}
		return nil, fmt.Errorf("reading policy: %w", err)
	}
	p, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("policy %s: %w", path, err)
	}
	p.Path = path
	return p, nil
}

// Parse decodes and validates policy YAML. Unknown keys are rejected, and
// rules or levels left out fall back to the built-in defaults.
func Parse(data []byte) (*Policy, error) {
	var raw Policy
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("invalid YAML: %w", err)
	}
	p := Default()
	if raw.RiskLevels != nil {
		p.RiskLevels = raw.RiskLevels
	}
	if raw.DenyAlways != nil {
		p.DenyAlways = raw.DenyAlways
	}
	if raw.ChangeTTL != 0 {
		p.ChangeTTL = raw.ChangeTTL
	}
	var errs []error
	for level, rule := range raw.Rules {
		def, ok := p.Rules[level]
		if !ok {
			errs = append(errs, fmt.Errorf("rules: unknown autonomy level %q (want one of %s)", level, strings.Join(Autonomies, ", ")))
			continue
		}
		if rule.Read != "" {
			def.Read = rule.Read
		}
		if rule.Write != "" {
			def.Write = rule.Write
		}
		if rule.Destructive != "" {
			def.Destructive = rule.Destructive
		}
		p.Rules[level] = def
	}
	errs = append(errs, p.validate())
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return p, nil
}

var patternRE = regexp.MustCompile(`^[A-Za-z0-9_./*?-]+$`)

func validPattern(field, p string) error {
	if p == "" {
		return nil
	}
	if !patternRE.MatchString(p) {
		return fmt.Errorf("%s: invalid pattern %q (letters, digits, _ . - / and the wildcards * ?)", field, p)
	}
	if _, err := path.Match(p, ""); err != nil {
		return fmt.Errorf("%s: invalid pattern %q: %v", field, p, err)
	}
	return nil
}

func (p *Policy) validate() error {
	var errs []error
	for risk, patterns := range p.RiskLevels {
		if !risk.valid() {
			errs = append(errs, fmt.Errorf("risk_levels: unknown risk %q (want read, write or destructive)", risk))
		}
		for _, pat := range patterns {
			if pat == "" {
				errs = append(errs, fmt.Errorf("risk_levels.%s: empty pattern", risk))
			}
			if err := validPattern("risk_levels."+string(risk), pat); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for _, level := range Autonomies {
		rule := p.Rules[level]
		if rule.Read != Allow && rule.Read != Deny {
			errs = append(errs, fmt.Errorf("rules.%s.read: %q is not allow or deny (reads create nothing to approve)", level, rule.Read))
		}
		for _, risk := range []Risk{RiskWrite, RiskDestructive} {
			if rule.Effect(risk).rank() == 0 {
				errs = append(errs, fmt.Errorf("rules.%s.%s: %q is not allow, needs_approval or deny", level, risk, rule.Effect(risk)))
			}
		}
		// A riskier action must never be easier than a safer one.
		if rule.Read.rank() > rule.Write.rank() || rule.Write.rank() > rule.Destructive.rank() {
			errs = append(errs, fmt.Errorf("rules.%s: effects must not get more permissive as risk grows (read: %s, write: %s, destructive: %s)",
				level, rule.Read, rule.Write, rule.Destructive))
		}
	}
	for i, d := range p.DenyAlways {
		field := fmt.Sprintf("deny_always[%d]", i)
		if d.Env == "" && d.Tool == "" && d.Namespace == "" && d.ResourceKind == "" && d.Name == "" {
			errs = append(errs, fmt.Errorf("%s: set at least one of env, tool, namespace, resource_kind, name", field))
		}
		for _, s := range [][2]string{{"env", d.Env}, {"tool", d.Tool}, {"namespace", d.Namespace}, {"resource_kind", d.ResourceKind}, {"name", d.Name}} {
			if err := validPattern(field+"."+s[0], s[1]); err != nil {
				errs = append(errs, err)
			}
		}
		for _, r := range d.Risks {
			if !r.valid() {
				errs = append(errs, fmt.Errorf("%s.risks: unknown risk %q", field, r))
			}
		}
	}
	if p.ChangeTTL < time.Minute || p.ChangeTTL > 24*time.Hour {
		errs = append(errs, fmt.Errorf("change_ttl: %s is out of range (1m to 24h)", p.ChangeTTL))
	}
	return errors.Join(errs...)
}

// Classify returns the risk policy.yaml assigns to tool: the most dangerous
// level whose patterns match it, or RiskNone if none do.
func (p *Policy) Classify(tool string) Risk {
	best := RiskNone
	for _, risk := range Risks {
		for _, pat := range p.RiskLevels[risk] {
			if glob(pat, tool) {
				best = Max(best, risk)
			}
		}
	}
	return best
}

// EffectiveRisk combines a tool's built-in risk with policy.yaml's
// classification. policy.yaml can raise a tool's risk but never lower it, so
// a broad pattern such as read: ["*"] can't make mutations free.
func (p *Policy) EffectiveRisk(tool string, builtin Risk) Risk {
	if builtin == RiskNone {
		return RiskNone
	}
	return Max(builtin, p.Classify(tool))
}

// Request is one call to decide on.
type Request struct {
	Tool     string
	Env      string
	Autonomy string
	// Risk is the tool's built-in risk, possibly raised for this call (for
	// example, scaling to zero replicas is destructive).
	Risk Risk
	// Target, as far as it is known. Empty fields match only deny rules that
	// don't select on them.
	Namespace string
	Kind      string
	Name      string
}

// Decision is the policy's verdict, with a reason a person can read.
type Decision struct {
	Effect Effect `json:"effect"`
	Risk   Risk   `json:"risk"`
	Reason string `json:"reason"`
}

// Decide evaluates a request. deny_always rules are checked first.
func (p *Policy) Decide(r Request) Decision {
	risk := p.EffectiveRisk(r.Tool, r.Risk)
	if risk == RiskNone {
		return Decision{Effect: Allow, Risk: risk, Reason: "not subject to environment policy"}
	}
	for _, d := range p.DenyAlways {
		if d.matches(r, risk) {
			reason := "deny_always rule (" + d.String() + ")"
			if d.Reason != "" {
				reason += ": " + d.Reason
			}
			return Decision{Effect: Deny, Risk: risk, Reason: reason}
		}
	}
	rule, ok := p.Rules[r.Autonomy]
	if !ok {
		return Decision{Effect: Deny, Risk: risk, Reason: fmt.Sprintf("env %s has unknown autonomy %q", r.Env, r.Autonomy)}
	}
	effect := rule.Effect(risk)
	var what string
	switch effect {
	case Allow:
		what = "are allowed"
		if risk != RiskRead {
			what += " without human approval"
		}
	case NeedsApproval:
		what = "need human approval"
	default:
		what = "are denied"
	}
	return Decision{
		Effect: effect,
		Risk:   risk,
		Reason: fmt.Sprintf("env %s has autonomy %q: %s actions %s", r.Env, r.Autonomy, risk, what),
	}
}

// UnmatchedPatterns returns risk_levels patterns that match none of tools,
// usually tools from modules that are disabled or not built yet.
func (p *Policy) UnmatchedPatterns(tools []string) []string {
	var out []string
	for _, risk := range Risks {
		for _, pat := range p.RiskLevels[risk] {
			if !slices.ContainsFunc(tools, func(t string) bool { return glob(pat, t) }) {
				out = append(out, pat)
			}
		}
	}
	return out
}

// DeniedError is returned when the policy denies a call.
type DeniedError struct {
	Tool     string
	Env      string
	Decision Decision
}

func (e *DeniedError) Error() string {
	return fmt.Sprintf("denied by policy: %s. This is a hard rule: do not retry or work around it; tell the user", e.Decision.Reason)
}
