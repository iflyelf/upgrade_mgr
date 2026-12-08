//go:build windows

package serverupdate

import "fmt"

// restartSelf Windows 下不允许覆盖运行中的 exe，交给服务管理器/人工重启。
func restartSelf(string) error {
	return fmt.Errorf("Windows 服务端自升级需由服务管理器重启")
}
