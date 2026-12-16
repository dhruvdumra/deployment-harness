package guard

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWithin(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state", "changes")
	cases := []struct {
		p    string
		want bool
	}{
		{root, true},
		{filepath.Join(root, "chg_abcdefgh.json"), true},
		{filepath.Join(root, "a", "b"), true},
		{filepath.Dir(root), false},
		{filepath.Join(filepath.Dir(root), "changes-old"), false},
		{filepath.Join(filepath.Dir(root), "other", "x"), false},
		{root + "x", false},
	}
	for _, c := range cases {
		if got := within(c.p, root); got != c.want {
			t.Errorf("within(%q, %q) = %v, want %v", c.p, root, got, c.want)
		}
	}
}

// TestWindowsPaths covers how Git Bash spells paths on Windows (/c/Users/...)
// and the file system's case-insensitivity.
func TestWindowsPaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows paths")
	}
	l := newLab(t, Options{})
	vol := filepath.VolumeName(l.root) // C:
	msys := "/" + strings.ToLower(strings.TrimSuffix(vol, ":")) + filepath.ToSlash(strings.TrimPrefix(l.root, vol))
	runShellCases(t, l, []shellCase{
		{"echo x > " + msys + "/state/changes/chg_abcdefgh.json", Deny, "protected-path"},
		{"rm -rf " + msys + "/state", Deny, "protected-path"},
		{"cat " + msys + "/scripts/build.sh", Allow, ""},
		{"echo x > " + strings.ToUpper(msys) + "/STATE/CHANGES/chg_x.json", Deny, "protected-path"},
		{"cat ~/.kube/config", Deny, "credentials"},
		{"go test ./...", Allow, ""},
	})
	if got := nativePath("/c/Users/me/repo"); got != `C:\Users\me\repo` {
		t.Errorf("nativePath = %q", got)
	}
	v := l.g.Check(Call{Tool: "Write", Input: map[string]any{"file_path": strings.ToUpper(filepath.Join(l.root, "state", "changes", "x.json"))}, Cwd: l.root})
	if v.Decision != Deny {
		t.Errorf("upper-case path to the change store: %+v", v)
	}
}
