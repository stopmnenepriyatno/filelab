//go:build darwin || linux

package jobs

import (
	"os/exec"
	"syscall"
)

// setChildProcGroup puts the child into its own process group so the
// supervisor can signal everything the child ever started, not just the
// direct process.
func setChildProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killChildProcGroup SIGKILLs the child's whole group. After the group
// leader was reaped the group id can in theory be recycled by a new
// process; the window between cmd.Wait returning and this call is the
// narrow one every process supervisor shares, and a wrong victim of a
// stray kill(-pgid) would require the recycling to happen in microseconds.
// ESRCH (group already empty) is the common successful outcome and is
// ignored.
func killChildProcGroup(pid int) {
	if pid <= 0 {
		return
	}
	// The negative pid addresses the group whose id equals the leader's pid.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
