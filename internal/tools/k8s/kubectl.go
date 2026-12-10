// Package k8s implements the read-only Kubernetes tools.
//
// Every call goes through kubectl via the safe executor with an explicit
// --context taken from the environment config, so there is never an implicit
// "current context". Arguments are validated and passed as --flag=value so a
// user-supplied value can never be read as an extra flag.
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

// run executes kubectl against env's context. raw skips redaction/truncation
// for machine-readable output that is parsed (and later redacted) by the caller.
func (k *kubectl) run(ctx context.Context, env string, args []string, raw bool) (*executor.Result, error) {
	e, err := k.tk.Config.Env(env)
	if err != nil {
		return nil, toolkit.Invalid("%v", err)
	}
	if e.K8sContext == "" {
		return nil, toolkit.Invalid("env %q has no k8s_context configured", env)
	}
	timeoutSec := int(math.Ceil(k.tk.Config.Limits.CommandTimeoutSec))
	argv := []string{"kubectl", "--context=" + e.K8sContext}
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
		return nil, fmt.Errorf("kubectl failed (env %s, context %s): %s", env, e.K8sContext, msg)
	}
	return res, nil
}

// getJSON runs a `get` with --output=json and decodes it into v.
func (k *kubectl) getJSON(ctx context.Context, env string, args []string, v any) error {
	res, err := k.run(ctx, env, append(args, "--output=json"), true)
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
