package runbooks

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dhruvdumra/deployment-harness/internal/toolkit"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryRunbooks(t *testing.T) {
	docs, notes, err := Index([]string{"../../../runbooks"})
	if err != nil || len(notes) > 0 {
		t.Fatalf("index: %v %v", err, notes)
	}
	if len(docs) < 4 {
		t.Fatalf("indexed %d runbooks", len(docs))
	}
	for query, want := range map[string]string{
		"KubePodCrashLooping":            "kubernetes/crashloop.md",
		"pod keeps restarting crashloop": "kubernetes/crashloop.md",
		"OOMKilled exit code 137":        "kubernetes/oomkilled.md",
		"ImagePullBackOff":               "kubernetes/image-pull.md",
		"rollout stuck":                  "kubernetes/image-pull.md",
		"5xx errors on checkout":         "services/high-error-rate.md",
	} {
		hits := Search(docs, query, 3)
		if len(hits) == 0 || hits[0].ID != want {
			t.Errorf("%q: got %+v, want %s first", query, hits, want)
		}
	}
}

func TestIndexAndSearch(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "db/postgres.md"), "---\ntitle: Postgres replication lag\ntags: [database]\nalerts: [PostgresReplicationLag]\n---\n\n## Check\n\nLook at pg_stat_replication.\n")
	write(t, filepath.Join(dir, "plain.md"), "# Disk full on nodes\n\nFree space with log rotation.\n")
	write(t, filepath.Join(dir, "notitle.md"), "just text about disks\n")
	write(t, filepath.Join(dir, ".hidden/secret.md"), "# Hidden disk notes\n")
	write(t, filepath.Join(dir, "notes.txt"), "disk disk disk")
	write(t, filepath.Join(dir, "huge.md"), strings.Repeat("disk ", MaxFileBytes/4))
	if runtime.GOOS != "windows" {
		if err := os.Symlink("/etc/hostname", filepath.Join(dir, "link.md")); err != nil {
			t.Fatal(err)
		}
	}
	docs, _, err := Index([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]Doc{}
	for _, d := range docs {
		ids[d.ID] = d
	}
	if len(docs) != 3 || ids["db/postgres.md"].Title != "Postgres replication lag" || ids["plain.md"].Title != "Disk full on nodes" ||
		ids["notitle.md"].Title != "notitle" {
		t.Errorf("indexed %+v (hidden dirs, non-Markdown, oversized files and symlinks are skipped)", ids)
	}
	if strings.Contains(ids["db/postgres.md"].Body, "alerts:") {
		t.Error("front matter must be stripped from the body")
	}

	hits := Search(docs, "PostgresReplicationLag", 5)
	if len(hits) != 1 || hits[0].ID != "db/postgres.md" || hits[0].Alerts[0] != "PostgresReplicationLag" {
		t.Errorf("alert search %+v", hits)
	}
	hits = Search(docs, "disk full", 5)
	if len(hits) < 2 || hits[0].ID != "plain.md" || hits[0].Snippet != "# Disk full on nodes" {
		t.Errorf("disk search %+v", hits)
	}
	if got := Search(docs, "the and of", 5); got != nil {
		t.Errorf("stop words alone match nothing: %+v", got)
	}

	_, notes, _ := Index([]string{filepath.Join(dir, "missing")})
	if len(notes) != 1 || !strings.Contains(notes[0], "does not exist") {
		t.Errorf("notes %v", notes)
	}
}

func TestGetOnlyOpensIndexedRunbooks(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a/crash.md"), "# Crash\n\nsteps\n")
	write(t, filepath.Join(filepath.Dir(dir), "outside.md"), "# Outside\n")
	tools := &Tools{dirs: []string{dir}}
	ctx := context.Background()
	got, err := tools.Get(ctx, GetInput{ID: "a/crash.md"})
	if err != nil || got.Title != "Crash" || !strings.Contains(got.Content, "steps") || got.Guidance == "" {
		t.Errorf("get %+v %v", got, err)
	}
	for _, id := range []string{"../outside.md", "/etc/passwd", "a/../../outside.md", filepath.Join(dir, "a/crash.md")} {
		var ie *toolkit.InputError
		if _, err := tools.Get(ctx, GetInput{ID: id}); err == nil || !asInput(err, &ie) {
			t.Errorf("%q: %v", id, err)
		}
	}
	if _, err := tools.Get(ctx, GetInput{ID: "crash"}); err == nil || !strings.Contains(err.Error(), "did you mean a/crash.md") {
		t.Errorf("suggestion: %v", err)
	}

	out, err := tools.Search(ctx, SearchInput{Query: "crash"})
	if err != nil || out.Count != 1 {
		t.Errorf("search %+v %v", out, err)
	}
	if _, err := tools.Search(ctx, SearchInput{Query: "?"}); err == nil {
		t.Error("a query with no words")
	}
}

func asInput(err error, target **toolkit.InputError) bool {
	ie, ok := err.(*toolkit.InputError)
	*target = ie
	return ok
}
