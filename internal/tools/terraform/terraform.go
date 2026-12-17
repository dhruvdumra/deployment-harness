// Package terraform implements the Terraform tools: reading state, previewing
// plans, and propose_tf_apply, which records a saved plan as a change and
// applies exactly that plan once it is approved.
//
// Every call runs the configured binary (terraform or tofu) through the safe
// executor with -chdir set to one of the environment's terraform_dirs, never a
// directory from the model. Plan files are kept in the change store, which
// the guard keeps the agent from writing.
package terraform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

// Tools implements the Terraform tools; exported methods are the tool bodies.
type Tools struct {
	tk  *toolkit.Toolkit
	now func() time.Time
}

// New returns the tools bound to tk.
func New(tk *toolkit.Toolkit) *Tools { return &Tools{tk: tk, now: time.Now} }

// addressRE matches resource addresses such as module.vpc.aws_subnet.private["a"].
var addressRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\-\[\]"/:*]{0,499}$`)

func validAddress(a, what string) error {
	if !addressRE.MatchString(a) {
		return toolkit.Invalid("invalid %s %q: expected a resource address such as aws_instance.web or module.vpc.aws_subnet.a[\"x\"]", what, a)
	}
	return nil
}

// root resolves an env's Terraform root module. dir must be one of the
// env's terraform_dirs, spelled as in the config.
func (t *Tools) root(env, dir string) (string, error) {
	e, err := t.tk.Config.Env(env)
	if err != nil {
		return "", toolkit.Invalid("%v", err)
	}
	if len(e.TerraformDirs) == 0 {
		return "", toolkit.Invalid("env %q has no terraform_dirs configured", env)
	}
	if dir == "" && len(e.TerraformDirs) == 1 {
		dir = e.TerraformDirs[0]
	}
	if !slices.Contains(e.TerraformDirs, dir) {
		return "", toolkit.Invalid("dir %q is not one of env %s's terraform_dirs: %s", dir, env, strings.Join(e.TerraformDirs, ", "))
	}
	abs := t.tk.Config.Resolve(dir)
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("terraform dir %s (%s) does not exist", dir, abs)
	}
	return abs, nil
}

func (t *Tools) binary() string { return t.tk.Config.Terraform.Binary }

// environ is what every Terraform run gets: no prompts, no update checks,
// and the env's AWS profile.
func (t *Tools) environ(env string) []string {
	vars := []string{"TF_IN_AUTOMATION=1", "TF_INPUT=0", "CHECKPOINT_DISABLE=1"}
	if p := t.tk.Config.Environments[env].AWSProfile; p != "" {
		vars = append(vars, "AWS_PROFILE="+p)
	}
	return vars
}

// run executes the binary in dir. raw skips redaction and truncation for
// output the caller parses (the toolkit redacts whatever the tool returns).
// A non-zero exit is returned as an error carrying Terraform's message,
// unless okCodes lists it.
func (t *Tools) run(ctx context.Context, env, dir string, args []string, raw bool, okCodes ...int) (*executor.Result, error) {
	argv := append([]string{t.binary(), "-chdir=" + dir}, args...)
	res, err := t.tk.Runner.Run(ctx, argv, executor.Options{Raw: raw, Env: t.environ(env), Timeout: t.tk.Config.Terraform.Timeout()})
	if err != nil {
		if errors.Is(err, executor.ErrNotFound) {
			return nil, fmt.Errorf("%s is not installed on the machine running devops-mcp (terraform.binary in config.yaml)", t.binary())
		}
		return nil, err
	}
	if res.ExitCode != 0 && !slices.Contains(okCodes, res.ExitCode) {
		return res, fmt.Errorf("%s %s failed (exit %d): %s", t.binary(), args[0], res.ExitCode, tfError(res))
	}
	return res, nil
}

var ansiRE = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

func stripANSI(s string) string { return ansiRE.ReplaceAllString(s, "") }

// tfError extracts Terraform's error text from a failed run.
func tfError(res *executor.Result) string {
	msg := strings.TrimSpace(stripANSI(res.Stderr))
	if msg == "" {
		msg = strings.TrimSpace(stripANSI(res.Stdout))
	}
	msg, _ = executor.Truncate(msg, 4000)
	return msg
}

// ensureInit runs `init` once for a root module that hasn't been
// initialized, with the dependency lock file read-only: init downloads
// providers and modules but must not change what the repository pins.
func (t *Tools) ensureInit(ctx context.Context, env, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, ".terraform")); err == nil {
		return nil
	}
	if _, err := t.run(ctx, env, dir, []string{"init", "-input=false", "-no-color", "-lockfile=readonly"}, false); err != nil {
		return fmt.Errorf("the root module isn't initialized and `init` failed; a person should run `%s init` in it: %w", t.binary(), err)
	}
	return nil
}

// --- tf_state_list

type StateListInput struct {
	Env    string `json:"env"`
	Dir    string `json:"dir,omitempty" jsonschema:"One of the env's terraform_dirs; optional when it has only one"`
	Filter string `json:"filter,omitempty" jsonschema:"Optional address prefix, e.g. module.vpc or aws_instance.web"`
}

type StateListOutput struct {
	Env       string   `json:"env"`
	Dir       string   `json:"dir"`
	Count     int      `json:"count"`
	Addresses []string `json:"addresses"`
	Note      string   `json:"note,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

const maxAddresses = 1000

func (t *Tools) StateList(ctx context.Context, in StateListInput) (StateListOutput, error) {
	dir, err := t.root(in.Env, in.Dir)
	if err != nil {
		return StateListOutput{}, err
	}
	args := []string{"state", "list"}
	if in.Filter != "" {
		if err := validAddress(in.Filter, "filter"); err != nil {
			return StateListOutput{}, err
		}
		args = append(args, in.Filter)
	}
	if err := t.ensureInit(ctx, in.Env, dir); err != nil {
		return StateListOutput{}, err
	}
	res, err := t.run(ctx, in.Env, dir, args, true, 1)
	if err != nil {
		return StateListOutput{}, err
	}
	out := StateListOutput{Env: in.Env, Dir: t.dirName(in.Env, in.Dir), Addresses: []string{}}
	if res.ExitCode != 0 {
		// A root module that was never applied has no state yet: that's an
		// empty list, not an error.
		if strings.Contains(res.Stderr+res.Stdout, "No state file was found") {
			out.Note = "No state yet: nothing has been applied in this root module."
			return out, nil
		}
		return StateListOutput{}, fmt.Errorf("%s state list failed (exit %d): %s", t.binary(), res.ExitCode, tfError(res))
	}
	for _, l := range strings.Split(stripANSI(res.Stdout), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out.Addresses = append(out.Addresses, l)
		}
	}
	out.Count = len(out.Addresses)
	if len(out.Addresses) > maxAddresses {
		out.Addresses, out.Truncated = out.Addresses[:maxAddresses], true
	}
	return out, nil
}

// dirName is the configured spelling of the dir the call used.
func (t *Tools) dirName(env, dir string) string {
	if dir == "" {
		if dirs := t.tk.Config.Environments[env].TerraformDirs; len(dirs) == 1 {
			return dirs[0]
		}
	}
	return dir
}

// --- tf_state_show

type StateShowInput struct {
	Env     string `json:"env"`
	Dir     string `json:"dir,omitempty" jsonschema:"One of the env's terraform_dirs; optional when it has only one"`
	Address string `json:"address" jsonschema:"Resource address from tf_state_list, e.g. aws_instance.web"`
}

type StateShowOutput struct {
	Env       string `json:"env"`
	Dir       string `json:"dir"`
	Address   string `json:"address"`
	Resource  string `json:"resource"`
	Note      string `json:"note"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (t *Tools) StateShow(ctx context.Context, in StateShowInput) (StateShowOutput, error) {
	dir, err := t.root(in.Env, in.Dir)
	if err != nil {
		return StateShowOutput{}, err
	}
	if err := validAddress(in.Address, "address"); err != nil {
		return StateShowOutput{}, err
	}
	if err := t.ensureInit(ctx, in.Env, dir); err != nil {
		return StateShowOutput{}, err
	}
	res, err := t.run(ctx, in.Env, dir, []string{"state", "show", in.Address}, false)
	if err != nil {
		return StateShowOutput{}, err
	}
	return StateShowOutput{
		Env: in.Env, Dir: t.dirName(in.Env, in.Dir), Address: in.Address, Resource: stripANSI(res.Stdout),
		Truncated: res.Truncated,
		Note: "Attributes Terraform marks sensitive are shown as (sensitive value); other secret-looking values " +
			"are redacted.",
	}, nil
}
