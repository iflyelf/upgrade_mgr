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
		"curl -fsSL --connect-timeout 10 -m 60 --retry 3",
		"wget -qO- -T 30",
		"需要 curl 或 wget 且下载成功",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js 缺少 curl/wget 接入命令: %q", want)
		}
	}
}
