package approve

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

var osGetppid = os.Getppid

// readProc reads a process from /proc: its name, its argv and its parent.
func readProc(pid int) (proc, int, bool) {
	dir := "/proc/" + strconv.Itoa(pid) + "/"
	stat, err := os.ReadFile(dir + "stat")
	if err != nil {
		return proc{}, 0, false
	}
	// pid (comm) state ppid ...; comm may itself contain spaces and parens.
	open, end := bytes.IndexByte(stat, '('), bytes.LastIndexByte(stat, ')')
	if open < 0 || end < open {
		return proc{}, 0, false
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 2 {
		return proc{}, 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return proc{}, 0, false
	}
	p := proc{pid: pid, comm: string(stat[open+1 : end])}
	if cmdline, err := os.ReadFile(dir + "cmdline"); err == nil && len(cmdline) > 0 {
		p.argv = strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	}
	return p, ppid, true
}
