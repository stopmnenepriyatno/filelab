//go:build !(darwin || linux)

package jobs

import (
	"os"
	"os/exec"
)

// Fallback for platforms without setpgid/kill(-pid): the supervisor falls
// back to the direct child, which is what exec.CommandContext already
// does. The deployment targets of this project (macOS, Linux) use the
// unix variant above.
func setChildProcGroup(cmd *exec.Cmd) {}

func killChildProcGroup(pid int) {
	if pid <= 0 {
		return
	}
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
}
