// Package executor runs external CLIs safely: argv lists only (never a shell),
// a timeout on every command, bounded capture, secret redaction and truncation.
package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dhruvdumra/deployment-harness/internal/redact"
)

// Defaults used when the corresponding Executor field is zero.
const (
	DefaultTimeout         = 120 * time.Second
	DefaultMaxOutputChars  = 20000
	DefaultMaxCaptureBytes = 32 << 20
)

var (
	ErrInvalidArgv = errors.New("invalid command")
	ErrNotFound    = errors.New("executable not found on PATH")
	ErrTimeout     = errors.New("command timed out")
)

// Options tune a single Run.
type Options struct {
	// Timeout overrides the executor default for this command.
	Timeout time.Duration
	// Raw skips redaction and truncation. Only for callers that parse machine
	// output (e.g. `-o json`) and redact whatever they derive from it; the
	// toolkit redacts every tool result, so nothing raw reaches the model.
	Raw bool
	// Env adds KEY=value variables to the command's environment (which is
	// otherwise this process's own).
	Env []string
	// Dir is the working directory (default: this process's).
	Dir string
}

// Result of a finished command. A non-zero exit code is not an error.
type Result struct {
	Argv      []string
	ExitCode  int
	Stdout    string
	Stderr    string
	Duration  time.Duration
	Truncated bool // output was shortened (char limit or capture limit)
	Overflow  bool // the capture limit was hit; output is incomplete
}

// OK reports whether the command exited 0.
func (r *Result) OK() bool { return r.ExitCode == 0 }

// Runner is what tools depend on, so tests can substitute a fake.
type Runner interface {
	Run(ctx context.Context, argv []string, opts Options) (*Result, error)
}

// Executor is the real Runner.
type Executor struct {
	Timeout         time.Duration
	MaxOutputChars  int
	MaxCaptureBytes int
	// LookPath resolves argv[0]; defaults to exec.LookPath.
	LookPath func(string) (string, error)
}

// Run executes argv without a shell.
func (e *Executor) Run(ctx context.Context, argv []string, opts Options) (*Result, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("%w: empty argv", ErrInvalidArgv)
	}
	for _, a := range argv {
		if strings.ContainsRune(a, 0) {
			return nil, fmt.Errorf("%w: NUL byte in argument", ErrInvalidArgv)
		}
	}
	for _, kv := range opts.Env {
		if k, _, ok := strings.Cut(kv, "="); !ok || k == "" || strings.ContainsRune(kv, 0) {
			return nil, fmt.Errorf("%w: bad environment variable %q", ErrInvalidArgv, kv)
		}
	}
	lookPath := e.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	path, err := lookPath(argv[0])
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, argv[0])
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = e.Timeout
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	capLimit := e.MaxCaptureBytes
	if capLimit <= 0 {
		capLimit = DefaultMaxCaptureBytes
	}
	stdout := &capBuffer{max: capLimit}
	stderr := &capBuffer{max: capLimit}

	cmd := exec.CommandContext(runCtx, path, argv[1:]...) // never a shell
	cmd.Stdout, cmd.Stderr = stdout, stderr               // stdin is /dev/null
	if len(opts.Env) > 0 {
		cmd.Env = append(os.Environ(), opts.Env...)
	}
	cmd.Dir = opts.Dir
	configureProcess(cmd)

	start := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(start)

	exitCode := 0
	if runErr != nil {
		if runCtx.Err() != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("%s canceled: %w", argv[0], ctx.Err())
			}
			return nil, fmt.Errorf("%w: %s after %s", ErrTimeout, argv[0], timeout)
		}
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return nil, fmt.Errorf("running %s: %w", argv[0], runErr)
		}
		exitCode = exitErr.ExitCode()
	}

	res := &Result{
		Argv:     append([]string(nil), argv...),
		ExitCode: exitCode,
		Duration: elapsed,
		Overflow: stdout.overflow || stderr.overflow,
	}
	out := strings.ToValidUTF8(stdout.buf.String(), "�")
	errOut := strings.ToValidUTF8(stderr.buf.String(), "�")
	res.Truncated = res.Overflow
	if !opts.Raw {
		// Redact before truncating so a secret can't be split across the cut.
		out, errOut = redact.String(out), redact.String(errOut)
		limit := e.MaxOutputChars
		if limit <= 0 {
			limit = DefaultMaxOutputChars
		}
		var t1, t2 bool
		out, t1 = Truncate(out, limit)
		errOut, t2 = Truncate(errOut, limit)
		res.Truncated = res.Truncated || t1 || t2
	}
	res.Stdout, res.Stderr = out, errOut
	return res, nil
}

// Truncate shortens s to at most limit characters (runes), appending a marker.
func Truncate(s string, limit int) (string, bool) {
	if limit < 0 || len(s) <= limit { // byte length <= limit implies rune count <= limit
		return s, false
	}
	n := 0
	for i := range s {
		if n == limit {
			rest := utf8.RuneCountInString(s[i:])
			return s[:i] + fmt.Sprintf("\n... [truncated %d chars]", rest), true
		}
		n++
	}
	return s, false
}

// capBuffer keeps at most max bytes and records whether more arrived. It always
// reports a full write so the child process never blocks or sees EPIPE.
type capBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (b *capBuffer) Write(p []byte) (int, error) {
	room := b.max - b.buf.Len()
	switch {
	case room >= len(p):
		b.buf.Write(p)
	case room > 0:
		b.buf.Write(p[:room])
		b.overflow = true
	case len(p) > 0:
		b.overflow = true
	}
	return len(p), nil
}
