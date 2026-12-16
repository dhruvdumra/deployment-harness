//go:build !linux && !darwin

package approve

import "os"

var osGetppid = os.Getppid

// readProc can't inspect processes on this system, so the ancestry check
// finds nothing; the environment-variable check still applies.
func readProc(int) (proc, int, bool) { return proc{}, 0, false }
