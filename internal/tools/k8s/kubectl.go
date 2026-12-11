// Package k8s implements the Kubernetes tools: read tools, and propose_*
// tools whose changes are applied through the change workflow.
//
// Every call goes through kubectl via the safe executor with an explicit
// --context taken from the environment config, so there is never an implicit
// "current context". Read tools use the env's k8s_context; everything a
// change does (dry run, re-check, apply) uses its k8s_write_context, which
// defaults to the same. Arguments are validated and passed as --flag=value so
// a user-supplied value can never be read as an extra flag.
package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

var (
	// DNS-1123 label: namespaces, container names.
	labelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	// DNS-1123 subdomain: pod, deployment and most object names.
	subdomainRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	kindRE      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.-]{0,99}$`)
	sinceRE     = regexp.MustCompile(`^[1-9][0-9]{0,4}[smh]$`)
	selectorRE  = regexp.MustCompile(`^[A-Za-z0-9_.\-/=!,() ]{1,500}$`)
)

func validLabel(v, what string) error {
	if !labelRE.MatchString(v) {
		return toolkit.Invalid("invalid %s %q: must be a DNS-1123 label (lowercase letters, digits, '-')", what, v)
	}
	return nil
}

func validName(v, what string) error {
	if !subdomainRE.MatchString(v) {
		return toolkit.Invalid("invalid %s %q: must be a DNS-1123 name (lowercase letters, digits, '-', '.')", what, v)
	}
	return nil
}

func validSelector(v, what string) error {
	if v == "" {
		return nil
	}
	if !selectorRE.MatchString(v) || strings.HasPrefix(v, "-") {
		return toolkit.Invalid("invalid %s %q", what, v)
	}
	return nil
}

func isSecretKind(kind string) bool {
	k := strings.ToLower(strings.SplitN(kind, ".", 2)[0])
	return k == "secret" || k == "secrets"
}

type kubectl struct {
	tk *toolkit.Toolkit
}

// run executes kubectl against env's read context. raw skips redaction and
// truncation for machine-readable output that the caller parses (the toolkit
// redacts whatever the tool returns).
func (k *kubectl) run(ctx context.Context, env string, args []string, raw bool) (*executor.Result, error) {
	return k.exec(ctx, env, false, args, raw)
}

// runWrite executes kubectl against env's write context.
func (k *kubectl) runWrite(ctx context.Context, env string, args []string, raw bool) (*executor.Result, error) {
	return k.exec(ctx, env, true, args, raw)
}

// writeContext returns the kubectl context env's changes run with.
func (k *kubectl) writeContext(env string) (string, error) {
	e, err := k.tk.Config.Env(env)
	if err != nil {
		return "", toolkit.Invalid("%v", err)
	}
	if e.WriteContext() == "" {
		return "", toolkit.Invalid("env %q has no k8s_context configured", env)
	}
	return e.WriteContext(), nil
}

func (k *kubectl) exec(ctx context.Context, env string, write bool, args []string, raw bool) (*executor.Result, error) {
	e, err := k.tk.Config.Env(env)
	if err != nil {
		return nil, toolkit.Invalid("%v", err)
	}
	kctx := e.K8sContext
	if write {
		kctx = e.WriteContext()
	}
	if kctx == "" {
		return nil, toolkit.Invalid("env %q has no k8s_context configured", env)
	}
	timeoutSec := int(math.Ceil(k.tk.Config.Limits.CommandTimeoutSec))
	argv := []string{"kubectl", "--context=" + kctx}
	if e.Kubeconfig != "" {
		argv = append(argv, "--kubeconfig="+k.tk.Config.Resolve(e.Kubeconfig))
	}
	argv = append(argv, fmt.Sprintf("--request-timeout=%ds", timeoutSec))
	argv = append(argv, args...)

	res, err := k.tk.Runner.Run(ctx, argv, executor.Options{Raw: raw})
	if err != nil {
		if errors.Is(err, executor.ErrNotFound) {
			return nil, errors.New("kubectl is not installed or not on the server's PATH")
		}
		return nil, err
	}
	if !res.OK() {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		if msg == "" {
			msg = fmt.Sprintf("exit code %d", res.ExitCode)
		}
		msg, _ = executor.Truncate(msg, 2000)
		return nil, &kubectlError{msg: fmt.Sprintf("kubectl failed (env %s, context %s): %s", env, kctx, msg), output: msg}
	}
	return res, nil
}

// kubectlError is a non-zero kubectl exit.
type kubectlError struct{ msg, output string }

func (e *kubectlError) Error() string { return e.msg }

// notFound reports whether err is kubectl saying the object doesn't exist.
func notFound(err error) bool {
	var ke *kubectlError
	return errors.As(err, &ke) && strings.Contains(ke.output, "(NotFound)")
}

// getJSON runs a `get` with --output=json against the read context and
// decodes it into v.
func (k *kubectl) getJSON(ctx context.Context, env string, args []string, v any) error {
	return k.getJSONAs(ctx, env, false, args, v)
}

func (k *kubectl) getJSONAs(ctx context.Context, env string, write bool, args []string, v any) error {
	res, err := k.exec(ctx, env, write, append(args, "--output=json"), true)
	if err != nil {
		return err
	}
	if res.Overflow {
		return errors.New("kubectl output too large; narrow the query with a selector")
	}
	if err := json.Unmarshal([]byte(res.Stdout), v); err != nil {
		return fmt.Errorf("parsing kubectl output: %w", err)
	}
	return nil
}
