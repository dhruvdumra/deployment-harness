package approve

import (
	"bytes"
	"encoding/binary"
	"os"

	"golang.org/x/sys/unix"
)

var osGetppid = os.Getppid

// readProc reads a process through sysctl: its name, its argv and its parent.
func readProc(pid int) (proc, int, bool) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || k.Proc.P_pid != int32(pid) {
		return proc{}, 0, false
	}
	comm := k.Proc.P_comm[:]
	if i := bytes.IndexByte(comm, 0); i >= 0 {
		comm = comm[:i]
	}
	p := proc{pid: pid, comm: string(comm), argv: procArgs(pid)}
	return p, int(k.Eproc.Ppid), true
}

// procArgs reads kern.procargs2: argc, the executable path, padding, then
// argc NUL-terminated arguments. It returns nil if it can't (other users'
// processes, for example).
func procArgs(pid int) []string {
	buf, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(buf) < 4 {
		return nil
	}
	argc := int(binary.LittleEndian.Uint32(buf[:4]))
	rest := buf[4:]
	i := bytes.IndexByte(rest, 0) // end of the executable path
	if i < 0 {
		return nil
	}
	rest = rest[i:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	var argv []string
	for len(argv) < argc && len(rest) > 0 {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			break
		}
		argv = append(argv, string(rest[:j]))
		rest = rest[j+1:]
	}
	return argv
}
