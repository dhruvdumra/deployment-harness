package scaffold

import (
	"strings"
	"testing"

	"github.com/dhruvdumra/deployment-harness/internal/policy"
)

func TestOrderedJSONRoundTrip(t *testing.T) {
	in := `{
  "zeta": 1,
  "alpha": {
    "b": [
      1.50,
      "x",
      true,
      null,
      {
        "y": 2,
        "x": 1
      }
    ],
    "a": "c"
  },
  "hooks": "make lint && make test > out.txt <in"
}
`
	o, err := ParseObject([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(o.Keys(), ","); got != "zeta,alpha,hooks" {
		t.Errorf("keys = %s", got)
	}
	out, err := Format(o)
	if err != nil {
		t.Fatal(err)
	}
	// Key order, number spelling and shell-ish strings all survive: no
	// & for &&, no re-sorted keys, 1.50 stays 1.50.
	if string(out) != in {
		t.Errorf("round trip changed the file:\n%s", out)
	}
}

func TestParseObjectRejects(t *testing.T) {
	for _, bad := range []string{`[]`, `"x"`, `{"a":1} {"b":2}`, `{"a":`, ``} {
		if _, err := ParseObject([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestObjectHelpers(t *testing.T) {
	o, err := ParseObject([]byte(`{"permissions":{"allow":["Bash(ls)"]},"n":3}`))
	if err != nil {
		t.Fatal(err)
	}
	p, err := o.Obj("permissions")
	if err != nil {
		t.Fatal(err)
	}
	n, err := p.AddStrings("allow", "Bash(ls)", "Bash(pwd)")
	if err != nil || n != 1 {
		t.Errorf("AddStrings added %d (%v), want 1: duplicates are skipped", n, err)
	}
	if got, _ := p.Strings("allow"); strings.Join(got, " ") != "Bash(ls) Bash(pwd)" {
		t.Errorf("allow = %v", got)
	}
	if _, err := o.Obj("n"); err == nil {
		t.Error("Obj on a number should fail")
	}
	if _, err := o.Strings("permissions"); err == nil {
		t.Error("Strings on an object should fail")
	}
}

var testTools = []Tool{
	{"k8s_get_pods", policy.RiskRead},
	{"propose_k8s_scale", policy.RiskWrite},
	{"apply_change", policy.RiskNone},
	{"get_change", policy.RiskNone},
}

func generated(t *testing.T, o Options) *Object {
	t.Helper()
	s := NewObject()
	if o.ProjectDir == "" {
		o.ProjectDir = "/p"
	}
	o.Tools = testTools
	if o.HookCommand == "" && o.HookShell == "" {
		o.HookCommand, o.HookArgs = "/usr/local/bin/devops-mcp", []string{"guard"}
	}
	if _, err := Apply(s, o); err != nil {
		t.Fatal(err)
	}
	return s
}

func parse(t *testing.T, s string) *Object {
	t.Helper()
	o, err := ParseObject([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func postureOf(files ...*Object) map[string]Check {
	var sf []SettingsFile
	for _, f := range files {
		sf = append(sf, SettingsFile{Settings: f})
	}
	out := map[string]Check{}
	for _, c := range Posture(sf) {
		out[c.Name] = c
	}
	return out
}

func TestPostureOfGeneratedSettings(t *testing.T) {
	for name, o := range map[string]Options{
		"exec hook":  {Sandbox: true},
		"shell hook": {Sandbox: true, HookShell: `bash "$CLAUDE_PROJECT_DIR/scripts/devops-mcp-dev.sh" guard`},
	} {
		t.Run(name, func(t *testing.T) {
			got := postureOf(generated(t, o))
			if len(got) != 5 {
				t.Errorf("checks = %v", got)
			}
			for _, c := range got {
				if !c.OK {
					t.Errorf("%s: %s", c.Name, c.Detail)
				}
			}
		})
	}
}

func TestPostureWithNothingSetUp(t *testing.T) {
	got := postureOf()
	for name, ok := range map[string]bool{
		"guard hook": false, "apply_change": true, "devops-approve": false, "sandbox": false, "kubeconfig": false,
	} {
		if c, found := got[name]; !found || c.OK != ok {
			t.Errorf("%s: got %+v, want ok=%v", name, c, ok)
		}
	}
}

func TestPostureWarnings(t *testing.T) {
	cases := []struct {
		name   string
		files  func(t *testing.T) []*Object
		check  string
		detail string
	}{
		{"hooks disabled locally", func(t *testing.T) []*Object {
			return []*Object{generated(t, Options{Sandbox: true}), parse(t, `{"disableAllHooks": true}`)}
		}, "guard hook", "disabled"},
		{"guard fails open", func(t *testing.T) []*Object {
			return []*Object{parse(t, `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"devops-mcp guard"}]}]}}`)}
		}, "guard hook", "onFailure"},
		{"guard not on Bash", func(t *testing.T) []*Object {
			return []*Object{parse(t, `{"hooks":{"PreToolUse":[{"matcher":"Read","hooks":[{"type":"command","command":"devops-mcp guard","onFailure":"block"}]}]}}`)}
		}, "guard hook", "not installed"},
		{"apply allowed by wildcard", func(t *testing.T) []*Object {
			return []*Object{parse(t, `{"permissions":{"allow":["mcp__devops__*"]}}`)}
		}, "apply_change", "allowed without asking"},
		{"sandbox off", func(t *testing.T) []*Object {
			return []*Object{generated(t, Options{Sandbox: true}), parse(t, `{"sandbox":{"enabled":false}}`)}
		}, "sandbox", "off"},
		{"sandbox escapable", func(t *testing.T) []*Object {
			return []*Object{generated(t, Options{Sandbox: true}), parse(t, `{"sandbox":{"allowUnsandboxedCommands":true}}`)}
		}, "sandbox", "allowUnsandboxedCommands"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := postureOf(tc.files(t)...)[tc.check]
			if c.OK || !strings.Contains(c.Detail, tc.detail) {
				t.Errorf("%s = %+v, want a warning mentioning %q", tc.check, c, tc.detail)
			}
		})
	}
	// Later files may tighten too: a local deny on apply_change is fine.
	c := postureOf(parse(t, `{"permissions":{"allow":["mcp__devops__*"]}}`), parse(t, `{"permissions":{"deny":["mcp__devops__apply_change"]}}`))["apply_change"]
	if !c.OK || !strings.Contains(c.Detail, "denied") {
		t.Errorf("apply_change = %+v", c)
	}
}

func TestApplyMergesWithoutLosingUserSettings(t *testing.T) {
	s := parse(t, `{
  "model": "opus",
  "permissions": {"allow": ["Bash(make test && make lint)"], "deny": ["Read(./.env)"]},
  "hooks": {"PreToolUse": [
    {"matcher": "Bash", "hooks": [
      {"type": "command", "command": "./my-hook.sh"},
      {"type": "command", "command": "/old/devops-mcp", "args": ["guard"]}
    ]}
  ]},
  "sandbox": {"enabled": false}
}`)
	o := Options{ProjectDir: "/p", Tools: testTools, HookCommand: "/new/devops-mcp", HookArgs: []string{"guard"}, Sandbox: true}
	if _, err := Apply(s, o); err != nil {
		t.Fatal(err)
	}
	out, _ := Format(s)
	text := string(out)
	for _, want := range []string{`"model": "opus"`, `"Bash(make test && make lint)"`, `"Read(./.env)"`, `./my-hook.sh`, `/new/devops-mcp`, `"enabled": false`} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %s in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "/old/devops-mcp") {
		t.Errorf("the old guard hook should be replaced:\n%s", text)
	}
	if strings.Index(text, `"model"`) > strings.Index(text, `"permissions"`) {
		t.Errorf("key order changed:\n%s", text)
	}
	// Applying again changes nothing.
	if _, err := Apply(s, o); err != nil {
		t.Fatal(err)
	}
	if again, _ := Format(s); string(again) != text {
		t.Errorf("second Apply changed the settings:\n%s", again)
	}
}
