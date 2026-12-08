package web

import (
	"os"
	"strings"
	"testing"
)

// TestHostBuildVersionFilter 版本分布卡片点击版本号应能筛选主机，
// 且筛选参数已接入 hostFilterQS（列表、导出、按筛选全选共用）。
func TestHostBuildVersionFilter(t *testing.T) {
	src, err := os.ReadFile("dist/assets/app.js")
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	body := string(src)
	for _, want := range []string{
		"agent_build_version: []",
		"addAll('agent_build_version', f.agent_build_version)",
		"hostFilterTag('agent_build_version', '构建版本'",
		"state.hostFilter.agent_build_version = [x.version]",
		"在主机列表中筛选该构建版本",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js 缺少构建版本筛选逻辑: %q", want)
		}
	}
}
