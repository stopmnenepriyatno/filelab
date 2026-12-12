//go:build darwin || linux

package jobs

import (
	"os/exec"
	"syscall"
)

// setChildProcGroup помещает потомка в собственную группу процессов,
// чтобы надзиратель мог послать сигнал всему, что потомок когда-либо
// запустил, а не только прямому процессу.
func setChildProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killChildProcGroup убивает сигналом SIGKILL всю группу потомка. После
// того как лидер группы собран (reap), id группы теоретически может быть
// переиспользован новым процессом; окно между возвратом cmd.Wait и этим
// вызовом — то узкое окно, которое разделяет любой процесс-супервизор, а
// случайной жертвой kill(-pgid) стало бы переиспользование, случись оно за
// микросекунды. ESRCH (группа уже пуста) — обычный успешный итог, его не
// учитывают.
func killChildProcGroup(pid int) {
	if pid <= 0 {
		return
	}
	// Отрицательный pid адресует группу, чей id равен pid лидера.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
