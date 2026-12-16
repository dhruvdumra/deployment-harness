// Package approve implements devops-approve, the out-of-band command a person
// uses to approve or reject changes the agent proposed.
//
// It is deliberately a separate program the agent can't drive: it refuses to
// approve from inside an AI agent's session (by its environment variables or
// its process ancestry), and every decision is confirmed by a person at a
// terminal.
package approve

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/audit"
	"github.com/dhruvdumra/deployment-harness/internal/changes"
	"github.com/dhruvdumra/deployment-harness/internal/config"
	"github.com/dhruvdumra/deployment-harness/internal/policy"
)

const usage = `devops-approve: approve or reject changes proposed through the devops MCP server.

Usage:
  devops-approve                              list changes waiting for approval or apply
  devops-approve [flags] <change-id>          show a change and approve it
  devops-approve reject [flags] <change-id>   reject a change
  devops-approve list [-all] [-env name]      list changes waiting for approval or apply
  devops-approve show <change-id>             show one change in full
  devops-approve watch [-env name]            prompt for each new change as it arrives

A change ID may be shortened to any unique prefix of 4 or more characters.
Approving and rejecting need a person at a terminal: they always ask for
confirmation, and refuse to run inside an AI agent's session.

Flags:
  -config path   config.yaml (default: $DEVOPS_CONFIG, ./config/config.yaml,
                 then ~/.config/devops-mcp/config.yaml)
  -m note        note to record with the approval or rejection
  -all           (list) include applied, failed, rejected, cancelled and expired
  -env name      (list, watch) only this environment
`

// App is one run of the command. main wires it to the real process; tests
// wire it to buffers.
type App struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) string
	// Interactive reports whether a person can answer prompts on Stdin.
	Interactive bool
	// Color enables ANSI colors on Stdout.
	Color bool
	// User identifies the approver, e.g. alice@laptop.
	User string
	// FindAgent reports an AI agent among this process's ancestors (main
	// wires it to AgentAncestor). Nil skips the check.
	FindAgent func() (name string, pid int, found bool)
	Version   string
	Now       func() time.Time
	// PollInterval is how often watch looks for new changes.
	PollInterval time.Duration

	style style
	lines chan string
	svc   *changes.Service
	audit *audit.Logger
	flags options
}

type options struct {
	config string
	note   string
	yes    bool
	all    bool
	env    string
}

// errUsage marks command-line mistakes (exit code 2).
var errUsage = errors.New("usage")

// Run executes the command and returns the process exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	a.style = style{on: a.Color}
	if a.Now == nil {
		a.Now = time.Now
	}
	if a.PollInterval == 0 {
		a.PollInterval = 2 * time.Second
	}
	err := a.run(ctx, args)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		fmt.Fprintf(a.Stderr, "devops-approve: %v\n\n%s", strings.TrimPrefix(err.Error(), "usage: "), usage)
		return 2
	case errors.Is(err, context.Canceled):
		return 130
	case errors.Is(err, io.EOF):
		fmt.Fprintln(a.Stderr, "devops-approve: no answer (end of input); nothing changed")
		return 1
	}
	// Errors can quote change records, so they are untrusted text too.
	fmt.Fprintf(a.Stderr, "devops-approve: %s\n", safe(err.Error()))
	return 1
}

func (a *App) run(ctx context.Context, args []string) error {
	cmd := "approve"
	if len(args) > 0 {
		switch args[0] {
		case "approve", "reject", "list", "show", "watch":
			cmd, args = args[0], args[1:]
		case "help", "-h", "-help", "--help":
			fmt.Fprint(a.Stdout, usage)
			return nil
		case "version", "-version", "--version":
			fmt.Fprintln(a.Stdout, a.Version)
			return nil
		}
	}
	positional, err := a.parseFlags(cmd, args)
	if err != nil {
		return err
	}
	if a.flags.yes {
		return fmt.Errorf("%w: -y was removed: a person confirms every approval at a terminal, so an agent or a "+
			"script can't approve a change", errUsage)
	}
	if cmd == "approve" && len(positional) == 0 {
		// Bare devops-approve: show what is waiting.
		cmd = "list"
	}

	switch cmd {
	case "approve", "reject", "watch":
		if err := a.refuseAgentShell(); err != nil {
			return err
		}
	}
	if err := a.open(cmd != "list" && cmd != "show"); err != nil {
		return err
	}
	switch cmd {
	case "list":
		return a.list()
	case "watch":
		return a.watch(ctx)
	}
	if len(positional) != 1 {
		return fmt.Errorf("%w: %s needs exactly one change ID", errUsage, cmd)
	}
	id, err := a.svc.Resolve(positional[0])
	if err != nil {
		return err
	}
	switch cmd {
	case "show":
		c, err := a.svc.Get(id)
		if err != nil {
			return err
		}
		renderChange(a.Stdout, a.style, c, a.Now())
		return nil
	case "reject":
		return a.decide(ctx, id, false)
	}
	return a.decide(ctx, id, true)
}

// parseFlags accepts flags before and after the positional arguments.
func (a *App) parseFlags(cmd string, args []string) ([]string, error) {
	fs := flag.NewFlagSet("devops-approve "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.flags.config, "config", "", "")
	fs.StringVar(&a.flags.note, "m", "", "")
	fs.BoolVar(&a.flags.yes, "y", false, "") // removed; parsed to explain why
	fs.BoolVar(&a.flags.all, "all", false, "")
	fs.StringVar(&a.flags.env, "env", "", "")
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%w: %v", errUsage, err)
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func (a *App) refuseAgentShell() error {
	for _, v := range agentMarkers {
		if a.Getenv(v) != "" {
			return fmt.Errorf("refusing to approve or reject changes from inside an AI agent's session ($%s is set). "+
				"Approvals must come from a person: run devops-approve in your own terminal", v)
		}
	}
	if a.FindAgent != nil {
		if name, pid, ok := a.FindAgent(); ok {
			return fmt.Errorf("refusing to approve or reject changes from inside an AI agent's session (%s, process %d, "+
				"started this command). Approvals must come from a person: run devops-approve in your own terminal, "+
				"not one the agent opened", name, pid)
		}
	}
	if !a.Interactive {
		return errors.New("devops-approve needs a terminal: a person confirms every approval and rejection. " +
			"Run it in your own terminal")
	}
	return nil
}

// open loads the config, the policy and the change store, and the audit log
// when the command records decisions.
func (a *App) open(decides bool) error {
	cfg, err := config.Load(a.flags.config)
	if err != nil {
		return err
	}
	path, required := cfg.PolicyPath()
	pol, err := policy.Load(path, required)
	if err != nil {
		return err
	}
	store, err := changes.OpenStore(cfg.ChangesDir())
	if err != nil {
		return err
	}
	if a.flags.env != "" {
		if _, err := cfg.Env(a.flags.env); err != nil {
			return err
		}
	}
	if decides {
		// Fail before anything is decided if the decision can't be audited.
		if a.audit, err = audit.New(cfg.AuditPath()); err != nil {
			return err
		}
	}
	a.svc = changes.NewService(cfg, pol, store)
	a.svc.Now = a.Now
	return nil
}

func (a *App) list() error {
	f := changes.Filter{Env: a.flags.env}
	if !a.flags.all {
		f.Statuses = []changes.Status{changes.StatusPending, changes.StatusApproved}
	}
	list, err := a.svc.List(f)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		// Name the directory: an empty list from the wrong config is a
		// common way to miss a change.
		dir := a.svc.Store().Dir()
		if a.flags.all {
			fmt.Fprintf(a.Stdout, "No changes in %s.\n", dir)
		} else {
			fmt.Fprintf(a.Stdout, "No changes are waiting for approval or apply in %s. (-all lists closed ones too.)\n", dir)
		}
		return nil
	}
	renderList(a.Stdout, a.style, list, a.Now())
	for _, c := range list {
		if c.EffectiveStatus(a.Now()) == changes.StatusPending {
			fmt.Fprintf(a.Stdout, "\nReview one with: devops-approve %s\n", c.ID)
			break
		}
	}
	return nil
}

// decide shows a change and approves (or rejects) it after confirmation.
func (a *App) decide(ctx context.Context, id string, approve bool) error {
	c, err := a.svc.Get(id)
	if err != nil {
		return err
	}
	renderChange(a.Stdout, a.style, c, a.Now())
	if err := a.reviewable(c, approve); err != nil {
		return err
	}
	ok, err := a.confirm(ctx, c, approve)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintln(a.Stdout, "Nothing changed.")
		return nil
	}
	return a.commit(c, approve)
}

// reviewable fails early, before any prompt, if the decision can't be made.
// The service checks again under the store lock when it is recorded.
func (a *App) reviewable(c *changes.Change, approve bool) error {
	st := c.EffectiveStatus(a.Now())
	switch {
	case st == changes.StatusInvalid:
		return c.CheckIntegrity()
	case approve && st == changes.StatusApproved && !c.AutoApproved():
		return fmt.Errorf("%s is already approved by %s", c.ID, safe(c.ApprovedBy()))
	case approve && st != changes.StatusPending && st != changes.StatusApproved:
		return fmt.Errorf("%s is %s; there is nothing to approve", c.ID, st)
	case !approve && !st.Open():
		return fmt.Errorf("%s is %s; there is nothing to reject", c.ID, st)
	}
	if approve {
		if _, err := a.svc.Check(c.Tool, c.Env, c.Risk, c.Target); err != nil {
			return fmt.Errorf("the policy no longer allows this change: %w", err)
		}
	}
	return nil
}

// commit records the decision, pinned to the version of the change that was
// shown, and audits it.
func (a *App) commit(c *changes.Change, approve bool) error {
	r := changes.Reviewer{By: a.User, Note: a.flags.note, Seen: c.Digest}
	var (
		updated *changes.Change
		err     error
		action  = "reject"
	)
	if approve {
		action = "approve"
		updated, err = a.svc.Approve(c.ID, r)
	} else {
		updated, err = a.svc.Reject(c.ID, r)
	}
	if err != nil {
		return err
	}
	if aerr := a.audit.Record(audit.Event{
		Tool: "devops-approve", Env: updated.Env, Status: audit.StatusOK,
		Args:     map[string]any{"action": action, "change_id": updated.ID, "note": a.flags.note},
		ChangeID: updated.ID, Approver: a.User, Risk: string(updated.Risk), Decision: string(updated.Policy.Effect),
	}); aerr != nil {
		fmt.Fprintf(a.Stderr, "warning: %s was recorded, but the audit log could not be written: %v\n", updated.ID, aerr)
	}
	if approve {
		fmt.Fprintf(a.Stdout, "%s %s as %s. The agent can apply it with apply_change until %s (%s).\n",
			a.style.green("Approved"), updated.ID, safe(a.User), clock(updated.ExpiresAt), relative(updated.ExpiresAt, a.Now()))
	} else {
		fmt.Fprintf(a.Stdout, "%s %s. It can no longer be applied.\n", a.style.red("Rejected"), updated.ID)
	}
	return nil
}

// confirm asks the person to confirm. Destructive changes must be confirmed
// by typing the target's name, so a reflexive "y" isn't enough.
func (a *App) confirm(ctx context.Context, c *changes.Change, approve bool) (bool, error) {
	if !approve {
		fmt.Fprintf(a.Stdout, "Reject %s? [y/N] ", c.ID)
		answer, err := a.readLine(ctx)
		return isYes(answer), err
	}
	if c.Risk == policy.RiskDestructive {
		fmt.Fprintf(a.Stdout, "%s This change is %s. Type the name of the target (%s) to approve it: ",
			a.style.red("!"), a.style.risk("destructive"), safe(c.Target.Name))
		answer, err := a.readLine(ctx)
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(answer) != c.Target.Name {
			fmt.Fprintln(a.Stdout, "The name did not match.")
			return false, nil
		}
		return true, nil
	}
	fmt.Fprintf(a.Stdout, "Approve %s in %s? [y/N] ", c.ID, a.style.bold(safe(c.Env)))
	answer, err := a.readLine(ctx)
	return isYes(answer), err
}

func isYes(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "y" || s == "yes"
}

// readLine reads one line from Stdin, giving up when ctx is cancelled.
func (a *App) readLine(ctx context.Context) (string, error) {
	if a.lines == nil {
		a.lines = make(chan string)
		go func() {
			r := bufio.NewReader(a.Stdin)
			for {
				line, err := r.ReadString('\n')
				if line != "" || err == nil {
					a.lines <- strings.TrimRight(line, "\r\n")
				}
				if err != nil {
					close(a.lines)
					return
				}
			}
		}()
	}
	select {
	case line, ok := <-a.lines:
		if !ok {
			fmt.Fprintln(a.Stdout)
			return "", io.EOF
		}
		return line, nil
	case <-ctx.Done():
		fmt.Fprintln(a.Stdout)
		return "", ctx.Err()
	}
}

// watch prompts for every change that starts waiting for approval.
func (a *App) watch(ctx context.Context) error {
	scope := "all environments"
	if a.flags.env != "" {
		scope = "env " + a.flags.env
	}
	fmt.Fprintf(a.Stdout, "Watching %s for changes that need approval. Press Ctrl-C to stop.\n\n", scope)
	seen := map[string]bool{}
	for {
		pending, err := a.svc.List(changes.Filter{Env: a.flags.env, Statuses: []changes.Status{changes.StatusPending}})
		if err != nil {
			return err
		}
		for i := len(pending) - 1; i >= 0; i-- { // oldest first
			c := pending[i]
			if seen[c.ID] {
				continue
			}
			seen[c.ID] = true
			if err := a.review(ctx, c); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(a.PollInterval):
		}
	}
}

// review shows one change in watch and acts on the answer.
func (a *App) review(ctx context.Context, c *changes.Change) error {
	renderChange(a.Stdout, a.style, c, a.Now())
	for {
		fmt.Fprint(a.Stdout, "[a]pprove, [r]eject or [s]kip? ")
		answer, err := a.readLine(ctx)
		if err != nil {
			return err
		}
		approve := false
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "a", "approve":
			approve = true
		case "r", "reject":
		case "s", "skip":
			fmt.Fprintf(a.Stdout, "Skipped %s; it is still pending.\n\n", c.ID)
			return nil
		default:
			continue
		}
		err = a.reviewable(c, approve)
		if err == nil && approve && c.Risk == policy.RiskDestructive {
			var ok bool
			if ok, err = a.confirm(ctx, c, true); err == nil && !ok {
				fmt.Fprintf(a.Stdout, "%s is still pending.\n\n", c.ID)
				return nil
			}
		}
		if err == nil {
			err = a.commit(c, approve)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
			return err
		}
		if err != nil {
			fmt.Fprintf(a.Stdout, "%s %v\n", a.style.red("Could not do that:"), err)
		}
		fmt.Fprintln(a.Stdout)
		return nil
	}
}
