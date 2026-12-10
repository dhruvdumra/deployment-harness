//go:build unix

package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func run(t *testing.T, e *Executor, argv []string, opts Options) *Result {
	t.Helper()
	res, err := e.Run(context.Background(), argv, opts)
	if err != nil {
		t.Fatalf("run %q: %v", argv, err)
	}
	return res
}

func TestNeverUsesAShell(t *testing.T) {
	res := run(t, &Executor{}, []string{"echo", "$HOME", ";", "rm", "-rf", "/", "|", "cat", "`id`"}, Options{})
	if res.Stdout != "$HOME ; rm -rf / | cat `id`\n" {
		t.Errorf("arguments were interpreted: %q", res.Stdout)
	}
}

func TestNonZeroExitIsAResultNotAnError(t *testing.T) {
	res := run(t, &Executor{}, []string{"sh", "-c", "echo out; echo oops >&2; exit 3"}, Options{})
	if res.OK() || res.ExitCode != 3 || res.Stdout != "out\n" || res.Stderr != "oops\n" {
		t.Errorf("res = %+v", res)
	}
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	start := time.Now()
	// The background sleep keeps stdout open; only killing the group ends it promptly.
	_, err := (&Executor{}).Run(context.Background(), []string{"sh", "-c", "sleep 30 & sleep 30"}, Options{Timeout: 200 * time.Millisecond})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %s; process group was not killed", elapsed)
	}
}

func TestParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	_, err := (&Executor{}).Run(ctx, []string{"sleep", "10"}, Options{})
	if err == nil || !strings.Contains(err.Error(), "canceled") || errors.Is(err, ErrTimeout) {
		t.Errorf("err = %v", err)
	}
}

func TestRedactsUnlessRaw(t *testing.T) {
	e := &Executor{}
	if res := run(t, e, []string{"echo", "password=hunter2"}, Options{}); res.Stdout != "password=[REDACTED]\n" {
		t.Errorf("stdout = %q", res.Stdout)
	}
	if res := run(t, e, []string{"sh", "-c", "echo token=abc123 >&2"}, Options{}); res.Stderr != "token=[REDACTED]\n" {
		t.Errorf("stderr = %q", res.Stderr)
	}
	if res := run(t, e, []string{"echo", "password=hunter2"}, Options{Raw: true}); res.Stdout != "password=hunter2\n" {
		t.Errorf("raw stdout = %q", res.Stdout)
	}
}

func TestTruncatesOutput(t *testing.T) {
	res := run(t, &Executor{MaxOutputChars: 10}, []string{"echo", "abcdefghijklmnopqrstuvwxyz"}, Options{})
	if !res.Truncated || !strings.HasPrefix(res.Stdout, "abcdefghij\n... [truncated 17 chars]") {
		t.Errorf("res = %+v", res)
	}
}

func TestCaptureLimit(t *testing.T) {
	res := run(t, &Executor{MaxCaptureBytes: 100}, []string{"sh", "-c", "yes | head -n 10000"}, Options{Raw: true})
	if !res.Overflow || !res.Truncated || len(res.Stdout) != 100 || !res.OK() {
		t.Errorf("overflow=%v truncated=%v len=%d exit=%d", res.Overflow, res.Truncated, len(res.Stdout), res.ExitCode)
	}
}

func TestRejectsBadCommands(t *testing.T) {
	e := &Executor{}
	ctx := context.Background()
	if _, err := e.Run(ctx, nil, Options{}); !errors.Is(err, ErrInvalidArgv) {
		t.Errorf("empty argv: %v", err)
	}
	if _, err := e.Run(ctx, []string{"echo", "a\x00b"}, Options{}); !errors.Is(err, ErrInvalidArgv) {
		t.Errorf("NUL byte: %v", err)
	}
	if _, err := e.Run(ctx, []string{"definitely-not-a-real-binary-xyz"}, Options{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing binary: %v", err)
	}
}

func TestTruncateIsRuneSafe(t *testing.T) {
	got, cut := Truncate("héllo wörld", 4)
	if !cut || !strings.HasPrefix(got, "héll\n") || !utf8.ValidString(got) {
		t.Errorf("got %q", got)
	}
	if got, cut := Truncate("short", 10); cut || got != "short" {
		t.Errorf("got %q %v", got, cut)
	}
}
