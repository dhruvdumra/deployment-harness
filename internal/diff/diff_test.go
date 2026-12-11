package diff

import (
	"fmt"
	"strings"
	"testing"
)

func numbered(n int) string {
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	return sb.String()
}

func TestEqualIsEmpty(t *testing.T) {
	if got := Unified("a", "b", "x\ny\n", "x\ny\n", 3); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestSingleChange(t *testing.T) {
	a := "spec:\n  containers:\n  - image: nginx:1.27-alpne\n    name: web\n"
	b := "spec:\n  containers:\n  - image: nginx:1.27-alpine\n    name: web\n"
	want := `--- live
+++ proposed
@@ -1,4 +1,4 @@
 spec:
   containers:
-  - image: nginx:1.27-alpne
+  - image: nginx:1.27-alpine
     name: web
`
	if got := Unified("live", "proposed", a, b, 3); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestContextIsLimitedAndHunksSplit(t *testing.T) {
	a := numbered(20)
	b := strings.Replace(strings.Replace(a, "line 2\n", "line two\n", 1), "line 18\n", "line eighteen\n", 1)
	want := `--- a
+++ b
@@ -1,4 +1,4 @@
 line 1
-line 2
+line two
 line 3
 line 4
@@ -16,5 +16,5 @@
 line 16
 line 17
-line 18
+line eighteen
 line 19
 line 20
`
	if got := Unified("a", "b", a, b, 2); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestNearbyChangesShareAHunk(t *testing.T) {
	a := numbered(10)
	b := strings.Replace(strings.Replace(a, "line 4\n", "four\n", 1), "line 7\n", "seven\n", 1)
	got := Unified("a", "b", a, b, 2)
	if strings.Count(got, "@@ ") != 1 {
		t.Errorf("changes 2 lines apart with context 2 should share one hunk:\n%s", got)
	}
}

func TestInsertAndDeleteAtEdges(t *testing.T) {
	for _, tc := range []struct {
		name, a, b, want string
	}{
		{"insert at start", "b\nc\n", "a\nb\nc\n", "@@ -1,2 +1,3 @@\n+a\n b\n c\n"},
		{"append", "a\n", "a\nb\n", "@@ -1 +1,2 @@\n a\n+b\n"},
		{"delete at end", "a\nb\n", "a\n", "@@ -1,2 +1 @@\n a\n-b\n"},
		{"from empty", "", "a\nb\n", "@@ -0,0 +1,2 @@\n+a\n+b\n"},
		{"to empty", "a\n", "", "@@ -1 +0,0 @@\n-a\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Unified("a", "b", tc.a, tc.b, 3)
			if want := "--- a\n+++ b\n" + tc.want; got != want {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestDiffIsMinimal(t *testing.T) {
	a := "a\nb\nc\nd\ne\n"
	b := "a\nc\nd\nx\ne\n"
	got := Unified("a", "b", a, b, 0)
	want := "--- a\n+++ b\n@@ -2 +1,0 @@\n-b\n@@ -4,0 +4 @@\n+x\n" // what `diff -U0` prints
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestHugeInputsFallBackToAValidDiff(t *testing.T) {
	var a, b strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&a, "a%d\n", i)
		fmt.Fprintf(&b, "b%d\n", i)
	}
	got := Unified("a", "b", a.String(), b.String(), 3)
	if !strings.HasPrefix(got, "--- a\n+++ b\n@@ -1,3000 +1,3000 @@\n-a0\n") || strings.Count(got, "\n+b") != 3000 {
		t.Errorf("unexpected fallback diff (first 200 chars): %q", got[:200])
	}
}
