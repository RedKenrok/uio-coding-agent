package procinfo

import (
	"bytes"

	"golang.org/x/sys/unix"
)

// readBootID reads the identifier of the current boot from the kernel. It changes on every restart, so a recorded PID from an earlier boot is never mistaken for a live process.
func readBootID() (string, error) { return unix.Sysctl("kern.bootsessionuuid") }

// Inspect reads the kernel's record of one process. It returns unix.ESRCH when the process does not exist.
func Inspect(pid int) (Process, error) {
	kernelProcess, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// A missing process can produce a zero-length sysctl result, which the wrapper reports as EIO. Ask the kernel separately before calling it gone.
		if _, sessionError := unix.Getsid(pid); sessionError == unix.ESRCH {
			return Process{}, unix.ESRCH
		}
		return Process{}, err
	}
	sessionID, err := unix.Getsid(pid)
	if err != nil {
		return Process{}, err
	}
	return Process{PID: pid, Parent: int(kernelProcess.Eproc.Ppid), Session: sessionID,
		Start: kernelProcess.Proc.P_starttime.Sec*1000000 + int64(kernelProcess.Proc.P_starttime.Usec),
		Name:  string(bytes.SplitN(kernelProcess.Proc.P_comm[:], []byte{0}, 2)[0]), Zombie: kernelProcess.Proc.P_stat == 5}, nil
}

// GroupAlive reports whether any process other than exclude still belongs to the process group. It ignores zombies, which cannot execute commands or hold files open.
func GroupAlive(group int, exclude int) (bool, error) {
	kernelProcesses, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return false, err
	}
	for _, kernelProcess := range kernelProcesses {
		if int(kernelProcess.Proc.P_pid) != exclude && int(kernelProcess.Eproc.Pgid) == group && kernelProcess.Proc.P_stat != 5 {
			return true, nil
		}
	}
	return false, nil
}
