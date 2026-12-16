package approve

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadProcSelf(t *testing.T) {
	p, ppid, ok := readProc(os.Getpid())
	if !ok {
		t.Fatal("could not read this process")
	}
	if ppid != os.Getppid() || p.pid != os.Getpid() {
		t.Errorf("pid %d ppid %d, want %d %d", p.pid, ppid, os.Getpid(), os.Getppid())
	}
	if len(p.argv) == 0 || !strings.HasPrefix(filepath.Base(p.argv[0]), "approve.test") {
		t.Errorf("argv %q", p.argv)
	}
	if !strings.HasPrefix(p.comm, "approve.test") {
		t.Errorf("comm %q", p.comm)
	}
}

// TestAgentAncestorHere logs what the ancestry check sees from the test
// process. It can't assert: CI runs without an agent, a developer's Claude
// Code session runs with one.
func TestAgentAncestorHere(t *testing.T) {
	name, pid, found := AgentAncestor()
	t.Logf("agent ancestor: found=%v name=%q pid=%d", found, name, pid)
}
