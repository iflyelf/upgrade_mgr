//go:build !windows

package serverupdate

import (
	"os"
	"syscall"
)

// restartSelf 在非 systemd/无服务管理器的场景下用新二进制替换当前进程。
// 监听 socket 由新进程重新创建，短暂中断不可避免。
func restartSelf(exe string) error {
	return syscall.Exec(exe, os.Args, os.Environ())
}
