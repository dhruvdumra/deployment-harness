// Package audit writes an append-only JSONL record of every tool call.
package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/dhruvdumra/deployment-harness/internal/redact"
)

// Status values.
const (
	StatusOK     = "ok"
	StatusError  = "error"
	StatusDenied = "denied" // refused by policy
)

// Event is one tool call (or approval decision) to record.
type Event struct {
	Tool     string
	Env      string
	Args     any // redacted before writing
	Status   string
	Result   any // hashed, never stored
	Error    string
	Duration time.Duration
	// Approver of the change this call applied, approved or rejected.
	Approver string
	ChangeID string
	Risk     string
	// Decision is the policy effect: allow, needs_approval or deny.
	Decision string
}

// Entry is the JSON line written to the log.
type Entry struct {
	TS         string  `json:"ts"`
	Tool       string  `json:"tool"`
	Env        string  `json:"env,omitempty"`
	Args       any     `json:"args"`
	Status     string  `json:"status"`
	ChangeID   string  `json:"change_id,omitempty"`
	Risk       string  `json:"risk,omitempty"`
	Decision   string  `json:"decision,omitempty"`
	ResultHash string  `json:"result_hash,omitempty"`
	Error      string  `json:"error,omitempty"`
	DurationMS int64   `json:"duration_ms"`
	Approver   *string `json:"approver"`
}

// Logger appends entries to a JSONL file. Safe for concurrent use.
type Logger struct {
	path string
	mu   sync.Mutex
	now  func() time.Time
}

// New creates the log's directory and checks the file is writable, so a bad
// path fails at startup rather than on the first tool call.
func New(path string) (*Logger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("audit log directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	return &Logger{path: path, now: time.Now}, nil
}

// Path returns the log file path.
func (l *Logger) Path() string { return l.path }

// Record appends one entry and syncs it to disk.
func (l *Logger) Record(ev Event) error {
	args, err := redact.Any(ev.Args)
	if err != nil {
		return fmt.Errorf("audit: encoding args: %w", err)
	}
	e := Entry{
		TS:         l.now().UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		Tool:       ev.Tool,
		Env:        ev.Env,
		Args:       args,
		Status:     ev.Status,
		ChangeID:   ev.ChangeID,
		Risk:       ev.Risk,
		Decision:   ev.Decision,
		Error:      redact.String(ev.Error),
		DurationMS: ev.Duration.Milliseconds(),
	}
	if ev.Approver != "" {
		e.Approver = &ev.Approver
	}
	if ev.Result != nil {
		if e.ResultHash, err = Hash(ev.Result); err != nil {
			return fmt.Errorf("audit: hashing result: %w", err)
		}
	}
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("audit: encoding entry: %w", err)
	}
	line = append(line, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	// O_APPEND: every write lands at the end; the file is never rewritten.
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	_, werr := f.Write(line)
	serr := f.Sync()
	cerr := f.Close()
	return errors.Join(werr, serr, cerr)
}

// Hash returns "sha256:<hex>" of v's JSON encoding.
func Hash(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
