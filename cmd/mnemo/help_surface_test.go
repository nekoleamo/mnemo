package main

import (
	"strings"
	"testing"
)

// TestTopLevelHelpSurface 首屏命令面收敛（F3）：`mnemo --help` 顶层 ≤26 条。
//
// 为什么守：`--help` 是新用户的第一屏，每多一条研究/内部工具，就多一次"这是干什么的"。
// 已摘到第二屏（仍可调用，`mnemo advanced` 会列出来）：blob / ingest / domain / model / feedback /
// card / inject / src / deep。inject 是 2026-11-27 让位给 `ui`（界面是人主动敲的，inject 只给钩子调）；
// deep 是 2026-11-28 进去的（深挖的运维面：离线预计算，人不会天天敲）。
func TestTopLevelHelpSurface(t *testing.T) {
	out, err := runCLI(t, "--help")
	if err != nil {
		t.Fatalf("--help: %v\n%s", err, out)
	}
	var n int
	var listed []string
	in := false
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Available Commands:") {
			in = true
			continue
		}
		if in && (line == "" || strings.HasPrefix(line, "Flags:")) {
			break
		}
		if in && strings.HasPrefix(line, "  ") {
			f := strings.Fields(line)
			if len(f) > 0 {
				n++
				listed = append(listed, f[0])
			}
		}
	}
	if n == 0 {
		t.Fatalf("没解析到命令列表：\n%s", out)
	}
	// 上限 27：2026-11-27 加 `timeline`（"按时间找"是 recall 的对偶入口，值得占一行）。
	// 再加就要先减一条 —— 首屏是新用户唯一会读的那一屏。
	if n > 27 {
		t.Fatalf("首屏 %d 条（目标 ≤27）：%v", n, listed)
	}
	for _, hidden := range []string{"blob", "ingest", "domain", "model", "feedback", "card", "inject", "src", "deep"} {
		for _, l := range listed {
			if l == hidden {
				t.Fatalf("%s 应退到第二屏（mnemo advanced），不该出现在首屏", hidden)
			}
		}
		// 退到第二屏 ≠ 不可用：顶层仍然能调
		if _, err := runCLI(t, hidden, "--help"); err != nil {
			t.Fatalf("%s 退到第二屏后仍应可直接调用：%v", hidden, err)
		}
	}
}
