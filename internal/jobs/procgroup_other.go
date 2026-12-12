//go:build !(darwin || linux)

package jobs

import (
	"os"
	"os/exec"
)

// Запасной вариант для платформ без setpgid/kill(-pid): надзиратель
// ограничивается прямым потомком, что exec.CommandContext и так уже
// делает. Целевые платформы этого проекта (macOS, Linux) используют
// unix-вариант выше.
func setChildProcGroup(cmd *exec.Cmd) {}

func killChildProcGroup(pid int) {
	if pid <= 0 {
		return
	}
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
}
