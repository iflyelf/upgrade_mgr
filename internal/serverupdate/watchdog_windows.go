//go:build windows

package serverupdate

import "fmt"

func launchWatchdog(string, []string) error {
	return fmt.Errorf("Windows 不支持启动回滚看门狗")
}
