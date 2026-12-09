// Package systemdunit 维护升级平台/Agent 的 systemd unit 中必须存在的启动限制与资源限制。
//
// 单元文件由安装器生成，但旧版本已安装的机器不会自动重装；Agent 自升级或服务端
// 自升级时调用 Ensure 增量更新这些托管指令，保留用户自定义的 Environment 等配置。
package systemdunit

import "strings"

// Directive 是一条托管指令。
type Directive struct {
	Section string
	Key     string
	Value   string
	Comment string
}

// Defaults 返回服务端与 Agent 共用的启动/资源限制。
func Defaults() []Directive {
	return []Directive{
		{"Unit", "StartLimitIntervalSec", "0", "# 禁用启动频率限制的时间窗口"},
		{"Unit", "StartLimitBurst", "0", "# 禁用启动尝试的次数限制"},
		{"Service", "TasksMax", "infinity", "# 系统任务数限制"},
		{"Service", "LimitCORE", "infinity", "# 核心转储限制"},
		{"Service", "LimitNOFILE", "infinity", "# 打开文件数限制"},
		{"Service", "LimitNPROC", "infinity", "# 进程数限制"},
	}
}

// Ensure 补齐或更新指定指令，保留其他内容与自定义注释。
//
// 旧模板曾把 StartLimitIntervalSec 写在 [Service]，这里会把它移到 [Unit]，
// 否则 systemd 会忽略并输出 Unknown key 警告。
func Ensure(content string, directives []Directive) string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for _, d := range directives {
		// 同一 key 如果出现在其它分区（例如旧模板把 StartLimit 写在 [Service]），先删掉。
		for i := len(lines) - 1; i >= 0; i-- {
			if !strings.HasPrefix(strings.TrimSpace(lines[i]), d.Key+"=") {
				continue
			}
			if sectionAt(lines, i) != d.Section {
				lines = append(lines[:i], lines[i+1:]...)
			}
		}
		ranges := sectionRanges(lines)
		r, ok := ranges[d.Section]
		if !ok {
			lines = append(lines, "", "["+d.Section+"]", d.Comment, d.Key+"="+d.Value)
			continue
		}
		idx := directiveIndex(lines, r[0], r[1], d.Key)
		if idx >= 0 {
			indent := lines[idx][:len(lines[idx])-len(strings.TrimLeft(lines[idx], " \t"))]
			lines[idx] = indent + d.Key + "=" + d.Value
			continue
		}
		insert := []string{d.Comment, d.Key + "=" + d.Value}
		if r[1] > 0 && strings.TrimSpace(lines[r[1]-1]) != "" {
			insert = append([]string{""}, insert...)
		}
		if r[1] >= len(lines) || strings.HasPrefix(strings.TrimSpace(lines[r[1]]), "[") {
			insert = append(insert, "")
		}
		lines = append(lines[:r[1]], append(insert, lines[r[1]:]...)...)
	}
	return strings.Join(lines, "\n")
}

func sectionRanges(lines []string) map[string][2]int {
	out := map[string][2]int{}
	name := ""
	start := 0
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			if name != "" {
				out[name] = [2]int{start, i}
			}
			name = strings.TrimSpace(t[1 : len(t)-1])
			start = i + 1
		}
	}
	if name != "" {
		out[name] = [2]int{start, len(lines)}
	}
	return out
}

func sectionAt(lines []string, idx int) string {
	name := ""
	for i := 0; i <= idx && i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			name = strings.TrimSpace(t[1 : len(t)-1])
		}
	}
	return name
}

func directiveIndex(lines []string, start, end int, key string) int {
	if start < 0 {
		start = 0
	}
	if end > len(lines) {
		end = len(lines)
	}
	for i := start; i < end; i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), key+"=") {
			return i
		}
	}
	return -1
}
