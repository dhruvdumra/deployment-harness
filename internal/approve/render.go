package approve

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/dhruvdumra/deployment-harness/internal/changes"
)

// safe makes untrusted text (the agent's reason, diffs built from cluster
// data) harmless to print on a terminal: control characters, including the
// escape sequences that could rewrite what the approver sees, and Unicode
// bidirectional overrides, which can reorder text on screen, are shown as
// visible escapes instead of being interpreted.
func safe(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.Is(unicode.Bidi_Control, r) || r == '\u200b' || r == '\ufeff':
			fmt.Fprintf(&b, `<U+%04X>`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// style applies ANSI colors when enabled.
type style struct{ on bool }

func (s style) wrap(code, text string) string {
	if !s.on || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s style) bold(t string) string   { return s.wrap("1", t) }
func (s style) dim(t string) string    { return s.wrap("2", t) }
func (s style) red(t string) string    { return s.wrap("31", t) }
func (s style) green(t string) string  { return s.wrap("32", t) }
func (s style) yellow(t string) string { return s.wrap("33", t) }

func (s style) status(st changes.Status) string {
	return s.statusAs(st, strings.ToUpper(safe(string(st))))
}

// statusAs colors text by status.
func (s style) statusAs(st changes.Status, text string) string {
	switch st {
	case changes.StatusPending:
		return s.wrap("1;33", text)
	case changes.StatusApproved, changes.StatusApplied:
		return s.wrap("1;32", text)
	case changes.StatusFailed, changes.StatusRejected, changes.StatusInvalid:
		return s.wrap("1;31", text)
	}
	return s.dim(text)
}

func (s style) risk(r string) string {
	switch r {
	case "destructive":
		return s.wrap("1;31", r)
	case "write":
		return s.yellow(r)
	}
	return r
}

// relative formats t relative to now: "3m ago", "in 12m".
func relative(t, now time.Time) string {
	d := t.Sub(now)
	future := d > 0
	if !future {
		d = -d
	}
	var v string
	switch {
	case d < time.Minute:
		v = fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		v = fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		v = fmt.Sprintf("%dh", int(d.Hours()))
	default:
		v = fmt.Sprintf("%dd", int(d.Hours()/24))
	}
	if future {
		return "in " + v
	}
	return v + " ago"
}

func clock(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// renderChange prints a change in full for review.
func renderChange(w io.Writer, s style, c *changes.Change, now time.Time) {
	st := c.EffectiveStatus(now)
	fmt.Fprintf(w, "%s  %s  %s  %s\n", s.bold(safe(c.ID)), s.status(st), s.risk(safe(string(c.Risk))), s.bold(safe(c.Env)))
	fmt.Fprintf(w, "%s\n\n", s.bold(safe(c.Summary)))

	row := func(label, value string) {
		if value != "" {
			fmt.Fprintf(w, "  %-10s %s\n", label, value)
		}
	}
	row("Reason", indentRest(safe(c.Reason), 13))
	row("Policy", safe(c.Policy.Reason))
	row("Target", safe(c.Target.String())+s.dim("  (context "+safe(c.Context)+")"))
	row("Proposed", fmt.Sprintf("%s (%s) via %s", clock(c.CreatedAt), relative(c.CreatedAt, now), safe(c.Tool)))
	if st.Open() || st == changes.StatusExpired {
		row("Expires", fmt.Sprintf("%s (%s)", clock(c.ExpiresAt), relative(c.ExpiresAt, now)))
	}
	if a := c.Approval; a != nil {
		who := safe(a.By)
		if a.Auto {
			who = "automatically, by policy"
		}
		row("Approved", fmt.Sprintf("%s, %s%s", who, relative(a.At, now), note(a.Note)))
	}
	if r := c.Rejection; r != nil {
		row("Rejected", fmt.Sprintf("by %s, %s%s", safe(r.By), relative(r.At, now), note(r.Note)))
	}
	if r := c.Cancellation; r != nil {
		row("Cancelled", fmt.Sprintf("by %s, %s%s", safe(r.By), relative(r.At, now), note(r.Note)))
	}
	if c.AppliedAt != nil {
		row("Applied", fmt.Sprintf("%s (%s)", clock(*c.AppliedAt), relative(*c.AppliedAt, now)))
	}
	row("Result", safe(c.Result))
	if c.Error != "" {
		row("Error", s.red(safe(c.Error)))
	}
	row("Undo", safe(c.Undo))

	if len(c.Warnings) > 0 {
		fmt.Fprintf(w, "\n  %s\n", s.bold("Warnings"))
		for _, warn := range c.Warnings {
			fmt.Fprintf(w, "    %s %s\n", s.yellow("!"), indentRest(safe(warn), 6))
		}
	}
	if c.Diff != "" {
		fmt.Fprintf(w, "\n  %s\n", s.bold("Diff"))
		for _, line := range strings.Split(strings.TrimRight(safe(c.Diff), "\n"), "\n") {
			switch {
			case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
				line = s.bold(line)
			case strings.HasPrefix(line, "+"):
				line = s.green(line)
			case strings.HasPrefix(line, "-"):
				line = s.red(line)
			case strings.HasPrefix(line, "@@"):
				line = s.dim(line)
			}
			fmt.Fprintf(w, "    %s\n", line)
		}
	}
	fmt.Fprintln(w)
}

func note(n string) string {
	if n == "" {
		return ""
	}
	return ": " + safe(n)
}

// indentRest indents every line after the first, for multi-line values.
func indentRest(s string, n int) string {
	return strings.ReplaceAll(s, "\n", "\n"+strings.Repeat(" ", n))
}

// renderList prints changes as a table.
func renderList(w io.Writer, s style, list []*changes.Change, now time.Time) {
	if len(list) == 0 {
		return
	}
	rows := [][]string{{"ID", "STATUS", "ENV", "RISK", "AGE", "EXPIRES", "SUMMARY"}}
	for _, c := range list {
		st := c.EffectiveStatus(now)
		expires := "-"
		if st.Open() {
			expires = strings.TrimPrefix(relative(c.ExpiresAt, now), "in ")
		}
		rows = append(rows, []string{
			safe(c.ID), safe(string(st)), safe(c.Env), safe(string(c.Risk)),
			strings.TrimSuffix(relative(c.CreatedAt, now), " ago"), expires, truncate(safe(oneLine(c.Summary)), 90),
		})
	}
	widths := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, cell := range r {
			widths[i] = max(widths[i], len([]rune(cell)))
		}
	}
	for i, r := range rows {
		var line strings.Builder
		for j, cell := range r {
			pad := strings.Repeat(" ", widths[j]-len([]rune(cell)))
			switch {
			case i == 0:
				cell = s.dim(cell)
			case j == 1:
				cell = s.statusAs(changes.Status(cell), cell)
			case j == 3:
				cell = s.risk(cell)
			}
			line.WriteString(cell)
			if j < len(r)-1 {
				line.WriteString(pad + "  ")
			}
		}
		fmt.Fprintln(w, line.String())
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
