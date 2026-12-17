// Package toolkit is the single choke point between infrastructure and the
// model. Every MCP tool is registered through Add, which checks the
// environment's policy, audits each call, and redacts and size-caps every
// result and error message before it is returned.
package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/executor"
	"github.com/dhruvdumra/deployment-harness/internal/httpapi"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
	"github.com/dhruvdumra/deployment-harness/internal/redact"
)

// Toolkit holds what tool modules need.
type Toolkit struct {
	Server *mcp.Server
	Config *config.Config
	Runner executor.Runner
	// HTTP makes the requests of HTTP-backed tools (Prometheus, Loki).
	HTTP   *httpapi.Client
	Audit  *audit.Logger
	Logger *slog.Logger
	// Policy is checked before every environment-scoped tool runs. Nil skips
	// the check, which only unit tests of a single module do.
	Policy *policy.Policy
	// Changes is the change workflow used by propose_* and apply_change.
	Changes *changes.Service

	tools []string
	risks map[string]policy.Risk
}

// Tools lists the names registered so far, in registration order.
func (tk *Toolkit) Tools() []string { return append([]string(nil), tk.tools...) }

// Risk returns a registered tool's built-in risk.
func (tk *Toolkit) Risk(name string) policy.Risk { return tk.risks[name] }

// InputError is a caller mistake (unknown env, malformed name, ...).
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

// Invalid returns an InputError.
func Invalid(format string, args ...any) error {
	return &InputError{Msg: fmt.Sprintf(format, args...)}
}

// Handler is a tool implementation. It never sees the MCP request: tools get
// typed input and return typed output; the toolkit does the rest.
type Handler[In, Out any] func(ctx context.Context, in In) (Out, error)

// CallDetails are facts about one call that only its handler knows, recorded
// in the call's audit entry. Handlers fill them in through Details.
type CallDetails struct {
	Env      string // when the input has no env (apply_change acts on a change's env)
	ChangeID string
	Approver string
	Decision *policy.Decision
}

type detailsKey struct{}

// Details returns the audit details of the call ctx belongs to. Outside a
// call it returns a throwaway value, so handlers can always write to it.
func Details(ctx context.Context) *CallDetails {
	if d, ok := ctx.Value(detailsKey{}).(*CallDetails); ok {
		return d
	}
	return &CallDetails{}
}

// Add registers a tool with its built-in risk. For tools whose input has an
// env, the environment's policy is checked before the handler runs (with
// policy.RiskNone, as for change management, it is not). Out should have a
// `truncated` bool field so callers can see when the result was shortened.
func Add[In, Out any](tk *Toolkit, risk policy.Risk, tool *mcp.Tool, h Handler[In, Out]) {
	name := tool.Name
	if tk.risks == nil {
		tk.risks = map[string]policy.Risk{}
	}
	tk.risks[name] = risk
	mcp.AddTool(tk.Server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (_ *mcp.CallToolResult, out Out, err error) {
		start := time.Now()
		var zero Out
		details := &CallDetails{}
		ctx = context.WithValue(ctx, detailsKey{}, details)
		defer func() {
			if r := recover(); r != nil {
				tk.Logger.Error("tool panicked", "tool", name, "panic", r, "stack", string(debug.Stack()))
				err = fmt.Errorf("internal error in %s", name)
				out = zero
				_ = tk.record(name, in, details, nil, err, start)
			}
		}()

		if denied := tk.checkPolicy(name, risk, in, details); denied != nil {
			if aerr := tk.record(name, in, details, nil, denied, start); aerr != nil {
				return nil, zero, auditFailed(tk, aerr)
			}
			return nil, zero, denied
		}

		res, herr := h(ctx, in)
		if herr != nil {
			msg := &callError{msg: redact.String(herr.Error()), cause: herr}
			if aerr := tk.record(name, in, details, nil, msg, start); aerr != nil {
				return nil, zero, auditFailed(tk, aerr)
			}
			return nil, zero, msg
		}
		safe, serr := Sanitize(res, tk.Config.Limits.MaxOutputChars)
		if serr != nil {
			tk.Logger.Error("sanitizing tool output failed", "tool", name, "err", serr)
			msg := fmt.Errorf("internal error: could not sanitize output of %s", name)
			_ = tk.record(name, in, details, nil, msg, start)
			return nil, zero, msg
		}
		if aerr := tk.record(name, in, details, safe, nil, start); aerr != nil {
			return nil, zero, auditFailed(tk, aerr)
		}
		return nil, safe, nil
	})
	tk.tools = append(tk.tools, name)
}

// callError carries a handler's redacted message while keeping the original
// error reachable for errors.As (to tell policy denials apart).
type callError struct {
	msg   string
	cause error
}

func (e *callError) Error() string { return e.msg }
func (e *callError) Unwrap() error { return e.cause }

// checkPolicy applies the env's policy to an environment-scoped call before
// any work is done. It returns a denial error, or nil to go ahead. Unknown
// envs are left to the handler, which reports them with the valid names.
func (tk *Toolkit) checkPolicy(name string, risk policy.Risk, in any, details *CallDetails) error {
	if tk.Policy == nil || risk == policy.RiskNone {
		return nil
	}
	scope := scopeOf(in)
	env, ok := tk.Config.Environments[scope.Env]
	if !ok {
		return nil
	}
	d := tk.Policy.Decide(policy.Request{
		Tool: name, Env: scope.Env, Autonomy: string(env.Autonomy), Risk: risk, Namespace: scope.Namespace,
	})
	details.Decision = &d
	if d.Effect == policy.Deny {
		return &policy.DeniedError{Tool: name, Env: scope.Env, Decision: d}
	}
	return nil
}

// Fail closed: a call that can't be audited doesn't return its result.
func auditFailed(tk *Toolkit, err error) error {
	tk.Logger.Error("audit write failed", "err", err)
	return errors.New("audit log write failed; refusing to return unaudited results (check the server's audit path)")
}

func (tk *Toolkit) record(tool string, in any, details *CallDetails, result any, callErr error, start time.Time) error {
	ev := audit.Event{
		Tool:     tool,
		Env:      scopeOf(in).Env,
		Args:     in,
		Status:   audit.StatusOK,
		Result:   result,
		Duration: time.Since(start),
		ChangeID: details.ChangeID,
		Approver: details.Approver,
	}
	if ev.Env == "" {
		ev.Env = details.Env
	}
	if d := details.Decision; d != nil {
		ev.Risk, ev.Decision = string(d.Risk), string(d.Effect)
	}
	if callErr != nil {
		ev.Status, ev.Error = audit.StatusError, callErr.Error()
		var denied *policy.DeniedError
		if errors.As(callErr, &denied) {
			ev.Status = audit.StatusDenied
			ev.Risk, ev.Decision = string(denied.Decision.Risk), string(denied.Decision.Effect)
		}
	}
	return tk.Audit.Record(ev)
}

type scope struct {
	Env       string `json:"env"`
	Namespace string `json:"namespace"`
}

// scopeOf reads the env and namespace fields of a tool input, if it has them.
func scopeOf(in any) scope {
	var s scope
	if b, err := json.Marshal(in); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// Sanitize redacts every string in v and caps its JSON size at maxChars,
// returning a value of the same type (so it still satisfies the tool's output
// schema). Dropped list items are reported via a top-level "truncated": true.
func Sanitize[Out any](v Out, maxChars int) (Out, error) {
	var zero Out
	g, err := redact.Any(v)
	if err != nil {
		return zero, err
	}
	g, cut := Cap(g, maxChars)
	if m, ok := g.(map[string]any); ok && cut {
		m["truncated"] = true
	}
	b, err := json.Marshal(g)
	if err != nil {
		return zero, err
	}
	var out Out
	if err := json.Unmarshal(b, &out); err != nil {
		return zero, err
	}
	return out, nil
}

// Cap shortens a JSON-generic value so it serializes to about maxChars:
// strings longer than maxChars are truncated, then the largest list is halved
// until the whole value fits. Reports whether anything was cut.
func Cap(v any, maxChars int) (any, bool) {
	cut := false
	holder := map[string]any{"v": capStrings(v, maxChars, &cut)}
	for jsonSize(holder["v"]) > maxChars {
		best := largestList(holder)
		if best.list == nil {
			break
		}
		best.set(best.list[:(len(best.list)+1)/2])
		cut = true
	}
	return holder["v"], cut
}

func capStrings(v any, maxChars int, cut *bool) any {
	switch t := v.(type) {
	case string:
		s, c := executor.Truncate(t, maxChars)
		*cut = *cut || c
		return s
	case map[string]any:
		for k, val := range t {
			t[k] = capStrings(val, maxChars, cut)
		}
	case []any:
		for i, val := range t {
			t[i] = capStrings(val, maxChars, cut)
		}
	}
	return v
}

type listRef struct {
	list []any
	set  func([]any)
	size int
}

func largestList(root map[string]any) listRef {
	var best listRef
	var walk func(v any, set func([]any))
	walk = func(v any, set func([]any)) {
		switch t := v.(type) {
		case map[string]any:
			for k, child := range t {
				walk(child, func(nl []any) { t[k] = nl })
			}
		case []any:
			if len(t) > 1 {
				if s := jsonSize(t); best.list == nil || s > best.size {
					best = listRef{list: t, set: set, size: s}
				}
			}
			for i, child := range t {
				walk(child, func(nl []any) { t[i] = nl })
			}
		}
	}
	walk(root, nil)
	return best
}

func jsonSize(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

// InputSchema infers T's JSON schema and lists the configured environments as
// an enum on its "env" property, so the model sees exactly which envs exist.
func InputSchema[T any](tk *Toolkit, patch func(props map[string]*jsonschema.Schema)) *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(fmt.Sprintf("input schema for %T: %v", *new(T), err))
	}
	if p, ok := s.Properties["env"]; ok {
		names := tk.Config.EnvNames()
		p.Enum = make([]any, len(names))
		for i, n := range names {
			p.Enum[i] = n
		}
		p.Description = "Target environment, one of: " + strings.Join(names, ", ") +
			". Required: if the user did not say which, ask them; never guess."
	}
	if patch != nil {
		patch(s.Properties)
	}
	return s
}

// ReadOnly annotations for tools that never change anything.
func ReadOnly(title string) *mcp.ToolAnnotations {
	no, yes := false, true
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: &no,
		IdempotentHint:  true,
		OpenWorldHint:   &yes,
	}
}

// Proposes annotations for propose_* tools: they read live state and record
// a change, but change no infrastructure.
func Proposes(title string) *mcp.ToolAnnotations {
	no, yes := false, true
	return &mcp.ToolAnnotations{
		Title:           title,
		DestructiveHint: &no,
		OpenWorldHint:   &yes,
	}
}

// Mutates annotations for tools that change infrastructure (apply_change).
func Mutates(title string) *mcp.ToolAnnotations {
	yes := true
	return &mcp.ToolAnnotations{
		Title:           title,
		DestructiveHint: &yes,
		OpenWorldHint:   &yes,
	}
}

// Bookkeeping annotations for tools that only touch the harness's own state
// (cancel_change).
func Bookkeeping(title string) *mcp.ToolAnnotations {
	no := false
	return &mcp.ToolAnnotations{
		Title:           title,
		DestructiveHint: &no,
		IdempotentHint:  true,
		OpenWorldHint:   &no,
	}
}
