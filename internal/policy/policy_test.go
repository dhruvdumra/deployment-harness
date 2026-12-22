package policy

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Every autonomy level × risk combination of the default policy.
func TestDefaultRulesEveryCombination(t *testing.T) {
	want := map[string]map[Risk]Effect{
		"high":   {RiskRead: Allow, RiskWrite: Allow, RiskDestructive: NeedsApproval},
		"medium": {RiskRead: Allow, RiskWrite: NeedsApproval, RiskDestructive: NeedsApproval},
		"low":    {RiskRead: Allow, RiskWrite: NeedsApproval, RiskDestructive: Deny},
	}
	p := Default()
	for _, autonomy := range Autonomies {
		for _, risk := range Risks {
			t.Run(autonomy+"/"+string(risk), func(t *testing.T) {
				d := p.Decide(Request{Tool: "some_tool", Env: "env1", Autonomy: autonomy, Risk: risk, Namespace: "demo", Kind: "Deployment", Name: "web"})
				if d.Effect != want[autonomy][risk] {
					t.Errorf("effect = %s, want %s (reason: %s)", d.Effect, want[autonomy][risk], d.Reason)
				}
				if d.Risk != risk {
					t.Errorf("risk = %s, want %s", d.Risk, risk)
				}
				if !strings.Contains(d.Reason, `autonomy "`+autonomy+`"`) || !strings.Contains(d.Reason, "env1") {
					t.Errorf("reason does not explain the rule: %q", d.Reason)
				}
			})
		}
	}
}

func TestDenyAlwaysDefaults(t *testing.T) {
	p := Default()
	for _, tc := range []struct {
		name string
		req  Request
		want Effect
	}{
		{"mutating kube-system is denied even at high autonomy",
			Request{Tool: "propose_k8s_scale", Autonomy: "high", Risk: RiskWrite, Namespace: "kube-system", Kind: "Deployment", Name: "coredns"}, Deny},
		{"reading kube-system is fine",
			Request{Tool: "k8s_get_pods", Autonomy: "low", Risk: RiskRead, Namespace: "kube-system"}, Allow},
		{"kube-node-lease too",
			Request{Tool: "propose_k8s_rollout_restart", Autonomy: "high", Risk: RiskWrite, Namespace: "kube-node-lease"}, Deny},
		{"mutating a Secret anywhere is denied",
			Request{Tool: "propose_k8s_apply", Autonomy: "high", Risk: RiskWrite, Namespace: "demo", Kind: "Secret", Name: "db"}, Deny},
		{"kinds match case-insensitively and in plural",
			Request{Tool: "propose_k8s_delete", Autonomy: "high", Risk: RiskDestructive, Namespace: "demo", Kind: "secrets", Name: "db"}, Deny},
		{"other namespaces follow the autonomy rules",
			Request{Tool: "propose_k8s_scale", Autonomy: "high", Risk: RiskWrite, Namespace: "kube-systems", Kind: "Deployment"}, Allow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := p.Decide(tc.req)
			if d.Effect != tc.want {
				t.Errorf("effect = %s, want %s (%s)", d.Effect, tc.want, d.Reason)
			}
			if tc.want == Deny && !strings.Contains(d.Reason, "deny_always") {
				t.Errorf("reason should name the deny_always rule: %q", d.Reason)
			}
		})
	}
}

func TestDenyRuleSelectorsCombine(t *testing.T) {
	p, err := Parse([]byte(`
deny_always:
  - {env: prod, tool: propose_k8s_scale, name: "payments-*", reason: "the payments team scales its own services"}
  - {namespace: hr, risks: [read, write, destructive]}
`))
	if err != nil {
		t.Fatal(err)
	}
	scale := Request{Tool: "propose_k8s_scale", Env: "prod", Autonomy: "high", Risk: RiskWrite, Namespace: "pay", Kind: "Deployment", Name: "payments-api"}
	if d := p.Decide(scale); d.Effect != Deny || !strings.Contains(d.Reason, "payments team") {
		t.Errorf("all selectors match: %+v", d)
	}
	other := scale
	other.Env = "staging"
	if d := p.Decide(other); d.Effect != Allow {
		t.Errorf("env differs, rule must not match: %+v", d)
	}
	other = scale
	other.Name = "checkout"
	if d := p.Decide(other); d.Effect != Allow {
		t.Errorf("name differs, rule must not match: %+v", d)
	}
	read := Request{Tool: "k8s_logs", Env: "dev", Autonomy: "high", Risk: RiskRead, Namespace: "hr"}
	if d := p.Decide(read); d.Effect != Deny {
		t.Errorf("risks: [read] must deny reads: %+v", d)
	}
	// Overriding deny_always replaces the defaults entirely.
	if d := p.Decide(Request{Tool: "propose_k8s_scale", Autonomy: "high", Risk: RiskWrite, Namespace: "kube-system"}); d.Effect != Allow {
		t.Errorf("explicit deny_always replaces the defaults: %+v", d)
	}
}

func TestClassificationCanRaiseButNeverLowerRisk(t *testing.T) {
	p, err := Parse([]byte(`
risk_levels:
  read: ["*"]
  write: [k8s_secret_read]
  destructive: [propose_k8s_rollout_restart]
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tool    string
		builtin Risk
		want    Risk
	}{
		{"propose_k8s_scale", RiskWrite, RiskWrite},                 // read: ["*"] cannot lower it
		{"propose_k8s_rollout_restart", RiskWrite, RiskDestructive}, // raised
		{"k8s_secret_read", RiskRead, RiskWrite},                    // the most dangerous match wins
		{"k8s_get_pods", RiskRead, RiskRead},
		{"apply_change", RiskNone, RiskNone}, // change management is never policy-checked
	} {
		if got := p.EffectiveRisk(tc.tool, tc.builtin); got != tc.want {
			t.Errorf("EffectiveRisk(%s, %s) = %s, want %s", tc.tool, tc.builtin, got, tc.want)
		}
	}
	d := p.Decide(Request{Tool: "propose_k8s_rollout_restart", Autonomy: "low", Risk: RiskWrite})
	if d.Effect != Deny || d.Risk != RiskDestructive {
		t.Errorf("raised to destructive in a low-autonomy env: %+v", d)
	}
}

func TestEscalatedRequestRisk(t *testing.T) {
	// A tool may raise the risk of one call (scaling to zero is destructive).
	d := Default().Decide(Request{Tool: "propose_k8s_scale", Env: "prod", Autonomy: "low", Risk: RiskDestructive})
	if d.Effect != Deny {
		t.Errorf("destructive in low autonomy must be denied: %+v", d)
	}
}

func TestPartialRulesMergeWithDefaults(t *testing.T) {
	p, err := Parse([]byte(`
rules:
  medium: {write: allow}
change_ttl: 30m
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Rules["medium"]; got != (Rule{Read: Allow, Write: Allow, Destructive: NeedsApproval}) {
		t.Errorf("medium = %+v", got)
	}
	if got := p.Rules["low"]; got != Default().Rules["low"] {
		t.Errorf("low should keep its default, got %+v", got)
	}
	if p.ChangeTTL != 30*time.Minute {
		t.Errorf("ttl = %s", p.ChangeTTL)
	}
	if len(p.DenyAlways) != len(Default().DenyAlways) {
		t.Errorf("deny_always should keep its default when not set")
	}
}

func TestValidation(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, want string
	}{
		{"unknown key", "risk_level: {}", "field risk_level not found"},
		{"unknown autonomy", "rules: {extreme: {read: allow}}", `unknown autonomy level "extreme"`},
		{"needs approval on reads", "rules: {low: {read: needs_approval}}", "rules.low.read"},
		{"unknown effect", "rules: {low: {write: maybe}}", `rules.low.write: "maybe"`},
		{"riskier must not be easier", "rules: {low: {destructive: allow}}", "must not get more permissive"},
		{"unknown risk level", "risk_levels: {dangerous: [x]}", `unknown risk "dangerous"`},
		{"bad pattern", "risk_levels: {read: ['k8s_[']}", "invalid pattern"},
		{"pattern with spaces", "risk_levels: {read: ['k8s get']}", "invalid pattern"},
		{"empty deny rule", "deny_always: [{reason: nope}]", "set at least one of"},
		{"bad deny risk", "deny_always: [{namespace: x, risks: [all]}]", `unknown risk "all"`},
		{"ttl too short", "change_ttl: 10s", "out of range"},
		{"ttl not a duration", "change_ttl: 15", "invalid YAML"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "policy.yaml")
	p, err := Load(missing, false)
	if err != nil || p.Path != "" || !reflect.DeepEqual(p, Default()) {
		t.Errorf("missing optional policy should give the default: %+v %v", p, err)
	}
	if _, err := Load(missing, true); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing required policy must fail: %v", err)
	}
	if err := os.WriteFile(missing, []byte("rules: {high: {destructive: deny}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err = Load(missing, false)
	if err != nil || p.Path != missing || p.Rules["high"].Destructive != Deny {
		t.Errorf("Load = %+v, %v", p, err)
	}
}

// The policy shipped in config/policy.yaml must stay equivalent to the
// built-in default, which is what users get without the file.
func TestShippedPolicyMatchesDefault(t *testing.T) {
	path := filepath.Join("..", "..", "config", "policy.yaml")
	p, err := Load(path, true)
	if err != nil {
		t.Fatal(err)
	}
	def := Default()
	if !reflect.DeepEqual(p.Rules, def.Rules) {
		t.Errorf("rules differ:\n shipped %+v\n default %+v", p.Rules, def.Rules)
	}
	if !reflect.DeepEqual(p.DenyAlways, def.DenyAlways) {
		t.Errorf("deny_always differs:\n shipped %+v\n default %+v", p.DenyAlways, def.DenyAlways)
	}
	if p.ChangeTTL != def.ChangeTTL {
		t.Errorf("change_ttl = %s, default %s", p.ChangeTTL, def.ChangeTTL)
	}
}

func TestUnmatchedPatterns(t *testing.T) {
	p, _ := Parse([]byte(`risk_levels: {read: [k8s_get_*, tf_plan], write: [propose_k8s_*]}`))
	got := p.UnmatchedPatterns([]string{"k8s_get_pods", "propose_k8s_scale"})
	if !reflect.DeepEqual(got, []string{"tf_plan"}) {
		t.Errorf("unmatched = %v", got)
	}
}

func TestDeniedErrorTellsTheAgentToStop(t *testing.T) {
	err := &DeniedError{Decision: Decision{Effect: Deny, Reason: "deny_always rule (namespace \"kube-system\")"}}
	if !strings.Contains(err.Error(), "kube-system") || !strings.Contains(err.Error(), "do not retry") {
		t.Errorf("error = %q", err)
	}
}

func TestKindMatches(t *testing.T) {
	for _, tc := range []struct {
		pattern, kind string
		want          bool
	}{
		{"Secret", "Secret", true},
		{"Secret", "secrets", true},
		{"secrets", "Secret", true},
		{"Secret", "secrets.v1", true},
		{"Ingress", "ingresses", true},
		{"NetworkPolicy", "networkpolicies", true},
		{"networkpolicies", "NetworkPolicy", true},
		{"Secret", "ConfigMap", false},
		{"Secret", "SecretStore", false},
		{"*Policy", "NetworkPolicy", true},
		{"Secret", "", false},
		{"", "anything", true},
	} {
		if got := kindMatches(tc.pattern, tc.kind); got != tc.want {
			t.Errorf("kindMatches(%q, %q) = %v, want %v", tc.pattern, tc.kind, got, tc.want)
		}
	}
}

func TestGlobCrossesSlashes(t *testing.T) {
	for _, c := range []struct {
		pattern, value string
		want           bool
	}{
		{"infra/*", "infra/envs/prod", true},
		{"infra/prod", "infra/prod", true},
		{"infra/prod", "infra/prod2", false},
		{"*/prod", "infra/envs/prod", true},
		{"infra/*", "other/prod", false},
		{"web-*", "web-1", true},
		{"", "anything/at/all", true},
	} {
		if got := glob(c.pattern, c.value); got != c.want {
			t.Errorf("glob(%q, %q) = %v, want %v", c.pattern, c.value, got, c.want)
		}
	}
	if _, err := Parse([]byte("deny_always:\n  - {tool: propose_tf_apply, name: \"infra/*\", reason: r}\n")); err != nil {
		t.Errorf("a path pattern: %v", err)
	}
}
