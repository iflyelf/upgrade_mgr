package handler

import (
	"strings"
	"testing"
)

// TestSSOSuccessPage 登录回调成功页需要播放与 consul_mgr 对齐的跳转动画。
func TestSSOSuccessPage(t *testing.T) {
	for _, want := range []string{
		"登录成功，正在跳转...",
		"location.replace('/')",
		"linear-gradient(135deg,#667eea 0%,#764ba2 100%)",
		`http-equiv="refresh"`,
	} {
		if !strings.Contains(ssoSuccessHTML, want) {
			t.Errorf("SSO 成功页缺少 %q", want)
		}
	}
	if strings.Contains(ssoSuccessHTML, "%%") {
		t.Error("SSO 成功页包含未展开的 %% 转义")
	}
}
