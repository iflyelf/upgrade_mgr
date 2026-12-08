//go:build !windows

package serverupdate

import (
	"os/exec"
	"syscall"
)

// launchWatchdog 在非 systemd-run 环境下拉起独立会话的看门狗进程。
func launchWatchdog(script string, args []string) error {
	cmd := exec.Command("/bin/bash", append([]string{script}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return nil
}
