package web

import (
	"os"
	"strings"
	"testing"
)

// TestInstallScriptAutoLoads 接入脚本页必须自动加载脚本信息与命令，
// 不要求用户先点「生成接入脚本」；按钮只用于主动轮换令牌。
func TestInstallScriptAutoLoads(t *testing.T) {
	src, err := os.ReadFile("dist/assets/app.js")
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	body := string(src)
	for _, want := range []string{
		"installScriptsTried",
		"/api/agent/install-monitor/token?format=json",
		"令牌在首次执行时自动创建",
		"16666/metrics",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js 缺少接入脚本自动加载/自检提示: %q", want)
		}
	}
}

// TestInstallScriptCurlFallback 组件安装脚本必须先试 curl，失败后自动切 wget
// （兼容老系统 curl_mime_free 等 libcurl 不匹配问题）。
func TestInstallScriptCurlFallback(t *testing.T) {
	src, err := os.ReadFile("dist/assets/app.js")
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	body := string(src)
	for _, want := range []string{
		"WARN: curl 下载失败，尝试 wget",
		"需要 curl 或 wget 下载安装脚本",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js 缺少 curl→wget 回退逻辑: %q", want)
		}
	}
}

// TestInstallScriptProvidesCurlAndWget Linux 接入同时给出 curl、wget 与自动回退三种命令。
func TestInstallScriptProvidesCurlAndWget(t *testing.T) {
	src, err := os.ReadFile("dist/assets/app.js")
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	body := string(src)
	for _, want := range []string{
		"Linux 接入命令 · curl",
		"Linux 接入命令 · wget",
		"Linux 接入命令 · 自动（curl → wget）",
		"curl -fsSL -m 3 --retry 3",
		"wget -q -c -T 30",
		"需要 curl 或 wget 且下载成功",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js 缺少 curl/wget 接入命令: %q", want)
		}
	}
}

// TestWindowsOneClickCommands Windows 区域需提供显式带 --server 的 PowerShell / CMD 一键安装命令。
func TestWindowsOneClickCommands(t *testing.T) {
	src, err := os.ReadFile("dist/assets/app.js")
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	body := string(src)
	for _, want := range []string{
		"Windows 一键安装 · PowerShell（含下载）",
		"Windows 一键安装 · CMD（含下载）",
		"var base = d.base_url || ''",
		"var winCmd = 'certutil -urlcache -f ' + (d.windows_url || '')",
		"install --server",
		"Net.WebClient",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js 缺少 Windows 一键安装文案: %q", want)
		}
	}
}

// TestInstallScriptAgentOnly 生成接入脚本需同时提供「仅接入 Agent」命令，
// 且原有 Agent + 监控客户端命令保持不变。
func TestInstallScriptAgentOnly(t *testing.T) {
	src, err := os.ReadFile("dist/assets/app.js")
	if err != nil {
		t.Fatalf("读取 app.js 失败: %v", err)
	}
	body := string(src)
	for _, want := range []string{
		"仅接入 Agent（不安装监控客户端）",
		"Linux 仅 Agent · curl",
		"Linux 仅 Agent · wget",
		"Linux 仅 Agent · 自动（curl → wget）",
		"Windows 仅 Agent · PowerShell（含下载）",
		"Windows 仅 Agent · CMD（含下载）",
		"Windows 仅 Agent 命令（已下载安装器）",
		"bash -s -- agent",
		"&& bash \"$f\" agent",
		"& $f agent --server",
		"iw.exe agent --server",
		// 原有 Agent + 监控客户端命令不能改变。
		"bash -s -- install -y",
		"& $f install --server",
		"iw.exe install --server",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js 缺少仅 Agent/原有接入命令: %q", want)
		}
	}
}
