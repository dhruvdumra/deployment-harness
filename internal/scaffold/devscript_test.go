package scaffold_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestDevScriptFallsBackToLastGoodBuild runs scripts/devops-mcp-dev.sh, the
// wrapper this repository's guard hook goes through, against a throwaway
// module: a compile error in the working tree must fall back to the last
// build that worked instead of failing (which would block every tool call).
func TestDevScriptFallsBackToLastGoodBuild(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found")
	}
	script, err := os.ReadFile("../../scripts/devops-mcp-dev.sh")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Each source change gets a later mtime, so the script sees it as newer
	// than the binary whatever the file system's timestamp resolution. The
	// clock starts an hour ahead: a build can take longer than any small
	// step on a slow runner, and the binary must never look newer.
	clock := time.Now().Add(time.Hour)
	touch := func(rel string) {
		t.Helper()
		clock = clock.Add(10 * time.Second)
		if err := os.Chtimes(filepath.Join(root, rel), clock, clock); err != nil {
			t.Fatal(err)
		}
	}
	program := func(version string) string {
		return "package main\n\nimport (\n\t\"fmt\"\n\t\"io\"\n\t\"os\"\n)\n\n" +
			"func main() {\n\tin, _ := io.ReadAll(os.Stdin)\n" +
			"\tfmt.Printf(\"" + version + " %v %s\", os.Args[1:], in)\n}\n"
	}
	write("scripts/devops-mcp-dev.sh", string(script))
	write("go.mod", "module example.com/devhook\n\ngo 1.25\n")
	write("go.sum", "")
	write("internal/.keep", "")
	write("cmd/devops-mcp/main.go", program("v1"))

	// PATH has bash's and go's directories but no devops-mcp.
	path := filepath.Dir(bash) + string(os.PathListSeparator) + filepath.Dir(goBin)
	if runtime.GOOS != "windows" {
		path += string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
	}
	run := func() (stdout, stderr string, code int) {
		t.Helper()
		cmd := exec.Command(bash, filepath.Join(root, "scripts", "devops-mcp-dev.sh"), "guard", "-config", "x.yaml")
		cmd.Env = append(os.Environ(), "PATH="+path)
		cmd.Stdin = strings.NewReader("event")
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		err := cmd.Run()
		code = 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return o.String(), e.String(), code
	}
	expect := func(step, wantOut, wantErr string, wantCode int) {
		t.Helper()
		out, errOut, code := run()
		if out != wantOut || code != wantCode || !strings.Contains(errOut, wantErr) {
			t.Errorf("%s: got stdout %q, exit %d, stderr:\n%s\nwant stdout %q, exit %d, stderr containing %q",
				step, out, code, errOut, wantOut, wantCode, wantErr)
		}
	}

	expect("first build", "v1 [guard -config x.yaml] event", "", 0)
	expect("nothing changed", "v1 [guard -config x.yaml] event", "", 0)

	write("cmd/devops-mcp/main.go", program("v1")+"func broken( {\n")
	touch("cmd/devops-mcp/main.go")
	expect("compile error", "v1 [guard -config x.yaml] event", "using the last build that did", 0)

	write("cmd/devops-mcp/main.go", program("v2"))
	touch("cmd/devops-mcp/main.go")
	expect("fixed", "v2 [guard -config x.yaml] event", "", 0)

	// No earlier build and none on PATH: fail clearly (exit 2 blocks the
	// call and shows the reason).
	if err := os.RemoveAll(filepath.Join(root, "bin")); err != nil {
		t.Fatal(err)
	}
	write("cmd/devops-mcp/main.go", "package main\n\nfunc broken( {\n")
	touch("cmd/devops-mcp/main.go")
	expect("no fallback", "", "no earlier build of devops-mcp to fall back to", 2)
}
