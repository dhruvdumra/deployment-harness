package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func lines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

func TestRecordWritesRedactedJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "audit.jsonl")
	l, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	l.now = func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 5e6, time.UTC) }
	result := map[string]any{"pods": 3}
	err = l.Record(Event{
		Tool: "k8s_get_pods", Env: "dev",
		Args:   map[string]any{"env": "dev", "namespace": "demo", "label_selector": "password=hunter2"},
		Status: StatusOK, Result: result, Duration: 1500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := lines(t, path)
	if len(got) != 1 {
		t.Fatalf("want 1 line, got %d", len(got))
	}
	if strings.Contains(got[0], "hunter2") {
		t.Errorf("args were not redacted: %s", got[0])
	}
	var e Entry
	if err := json.Unmarshal([]byte(got[0]), &e); err != nil {
		t.Fatal(err)
	}
	wantHash, _ := Hash(result)
	if e.TS != "2026-12-10T12:00:00.005Z" || e.Tool != "k8s_get_pods" || e.Env != "dev" || e.Status != "ok" ||
		e.ResultHash != wantHash || e.DurationMS != 1500 || e.Approver != nil {
		t.Errorf("entry = %+v", e)
	}
	if !strings.Contains(got[0], `"approver":null`) {
		t.Errorf("approver must be explicit null until approvals exist: %s", got[0])
	}
}

func TestAppendsWithoutRewriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(path, []byte(`{"existing":true}`+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	l, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Record(Event{Tool: "t", Status: StatusError, Error: "boom token=abc123"}); err != nil {
		t.Fatal(err)
	}
	got := lines(t, path)
	if len(got) != 2 || got[0] != `{"existing":true}` {
		t.Fatalf("lines = %q", got)
	}
	if strings.Contains(got[1], "abc123") || !strings.Contains(got[1], `"status":"error"`) {
		t.Errorf("entry = %s", got[1])
	}
}

func TestConcurrentRecordsStayWholeLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l.Record(Event{Tool: "t", Args: map[string]int{"i": i}, Status: StatusOK, Result: strings.Repeat("x", 5000)}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got := lines(t, path)
	if len(got) != 50 {
		t.Fatalf("want 50 lines, got %d", len(got))
	}
	for _, line := range got {
		if !json.Valid([]byte(line)) {
			t.Fatalf("corrupt line: %q", line)
		}
	}
}

func TestNewFailsOnUnwritablePath(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(filepath.Join(file, "audit.jsonl")); err == nil {
		t.Error("expected an error when the directory is a file")
	}
}

func TestRecordsChangeFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Record(Event{Tool: "apply_change", Env: "prod", Args: map[string]any{"change_id": "chg_abcdefgh"},
		Status: StatusOK, ChangeID: "chg_abcdefgh", Risk: "write", Decision: "needs_approval", Approver: "alice@laptop"}); err != nil {
		t.Fatal(err)
	}
	var e Entry
	if err := json.Unmarshal([]byte(lines(t, path)[0]), &e); err != nil {
		t.Fatal(err)
	}
	if e.ChangeID != "chg_abcdefgh" || e.Risk != "write" || e.Decision != "needs_approval" || e.Approver == nil || *e.Approver != "alice@laptop" {
		t.Errorf("entry = %+v", e)
	}
}

func TestReadFiltersNewestFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	i := 0
	l.now = func() time.Time { i++; return base.Add(time.Duration(i) * time.Minute) }
	record := func(tool, env, status, change string) {
		t.Helper()
		if err := l.Record(Event{Tool: tool, Env: env, Args: map[string]any{}, Status: status, ChangeID: change}); err != nil {
			t.Fatal(err)
		}
	}
	record("k8s_get_pods", "dev", StatusOK, "")                   // 09:01
	record("propose_k8s_scale", "prod", StatusOK, "chg_aaaaaaaa") // 09:02
	record("propose_k8s_scale", "prod", StatusDenied, "")         // 09:03
	record("devops-approve", "prod", StatusOK, "chg_aaaaaaaa")    // 09:04
	record("apply_change", "prod", StatusOK, "chg_aaaaaaaa")      // 09:05
	// Garbage and an over-long line must not break reading.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("not json\n" + `{"ts":"x","tool":"` + strings.Repeat("a", maxLine) + "\"}\n")
	_ = f.Close()
	record("k8s_logs", "dev", StatusError, "") // 09:06

	tools := func(es []Entry) string {
		var names []string
		for _, e := range es {
			names = append(names, e.Tool)
		}
		return strings.Join(names, ",")
	}
	for _, tc := range []struct {
		name string
		q    Query
		want string
	}{
		{"everything, newest first", Query{}, "k8s_logs,apply_change,devops-approve,propose_k8s_scale,propose_k8s_scale,k8s_get_pods"},
		{"limit keeps the newest", Query{Limit: 2}, "k8s_logs,apply_change"},
		{"env", Query{Env: "dev"}, "k8s_logs,k8s_get_pods"},
		{"tool pattern", Query{Tool: "propose_*"}, "propose_k8s_scale,propose_k8s_scale"},
		{"denials", Query{Status: StatusDenied}, "propose_k8s_scale"},
		{"one change's history", Query{ChangeID: "chg_aaaaaaaa"}, "apply_change,devops-approve,propose_k8s_scale"},
		{"since", Query{Since: base.Add(4 * time.Minute)}, "k8s_logs,apply_change,devops-approve"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, unreadable, err := Read(path, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			if tools(got) != tc.want {
				t.Errorf("got %s, want %s", tools(got), tc.want)
			}
			if unreadable != 2 {
				t.Errorf("unreadable = %d, want 2", unreadable)
			}
		})
	}
	if _, _, err := Read(path, Query{Tool: "["}); err == nil {
		t.Error("bad pattern should fail")
	}
	if got, _, err := Read(filepath.Join(t.TempDir(), "none.jsonl"), Query{}); err != nil || got != nil {
		t.Errorf("missing log: %v %v", got, err)
	}
}
