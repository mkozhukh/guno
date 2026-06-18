//go:build unix

package guno

import (
	"os"
	"os/exec"
	"syscall"
)

// setProcessGroup makes the command start in its own process group so the whole
// group (including children) can be signalled at once.
//
// This matters for LibreOffice: the "soffice" executable is a launcher
// (oosplash) that forks the real "soffice.bin" as a child. Signalling only the
// launcher PID leaves "soffice.bin" orphaned and running. Putting the launcher
// in its own group lets us reap the entire tree.
func setProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// terminateProcessGroup sends SIGINT to the entire process group led by p.
func terminateProcessGroup(p *os.Process) error {
	return signalProcessGroup(p, syscall.SIGINT)
}

// killProcessGroup sends SIGKILL to the entire process group led by p.
func killProcessGroup(p *os.Process) error {
	return signalProcessGroup(p, syscall.SIGKILL)
}

func signalProcessGroup(p *os.Process, sig syscall.Signal) error {
	if p == nil {
		return nil
	}
	// Negative PID targets the process group. We started the process with
	// Setpgid, so its PID is the group leader / PGID.
	if pgid, err := syscall.Getpgid(p.Pid); err == nil {
		if err := syscall.Kill(-pgid, sig); err == nil {
			return nil
		}
	}
	// Fall back to signalling just the process.
	return p.Signal(sig)
}
