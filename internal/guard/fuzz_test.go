package guard

import "testing"

// FuzzShell looks for inputs that crash the analyzer. Check turns a crash
// into a denial, so this calls the analyzer directly to see them.
func FuzzShell(f *testing.F) {
	for _, s := range []string{
		"kubectl delete pod x", "bash -c 'eval \"$x\"'", "make deploy", "a=$(b <<EOF\nc\nEOF\n)",
		"cat <<'X' | sh\nkubectl get\nX", "${a:-b} c", "ku{be,}ctl", "f() { g | h & }", "echo $'\\x00'",
		"python3 -c 'import os'", "x=(a b); ${x[@]}", "[[ -f a ]] && { cd b; rm -rf c; }",
	} {
		f.Add(s)
	}
	dir := f.TempDir()
	g, err := New(Options{Home: dir, Protected: []string{dir + "/state"}, Credentials: []string{"~/.kube"}})
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, cmd string) {
		g.checkShell(cmd, dir)
	})
}
