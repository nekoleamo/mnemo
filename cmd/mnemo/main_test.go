package main

import (
	"os"
	"testing"
)

// TestMain 把默认库解析链（`$MNEMO_DB` / `$MNEMO_HOME`）隔离到临时目录，
// 并钉住"测试期间绝不真的跑后台维护"。
//
// 为什么必须有第一段：doctor 的“幽灵库”检查（§85）会看**默认库**是否存在，而默认库按
// `$MNEMO_DB` → `$MNEMO_HOME` → `~/.mnemo` 解析 —— 不隔离就会读到开发机上的真库
// （本机就有一份 344 KB 的误建库），测试于是变成“取决于这台机器上有什么”。
//
// 为什么必须有第二段（2026-11-27 实测，CPU 卡死的真凶）：走 inject / mcp 路径的用例会调
// `maybeSpawnMaintain`，它 spawn 一个**脱离进程组**的 `mnemo maintain` 子进程；子进程继承了
// 真实 HOME，于是自动探测到 ~/.pi/agent/sessions（496 个文件）开始整库索引。
// 一次 `go test ./cmd/mnemo` 会留下 **86 个**这样的孤儿，合计 **约 600% CPU**（≈6 核跑满），
// 人感觉就是"一改代码就整机卡住"；清掉后立刻归零。
//
// 三条开关各挡一层；需要真实 spawn 的用例自己 t.Setenv 覆盖（优先级更高）：
//   - MNEMO_MAINT=0         → maybeSpawnMaintain 直接返回
//   - MNEMO_AUTODETECT=0    → 万一还有别的路径 spawn，子进程也不登记真实会话目录
//   - MNEMO_REFRESH_DERIVED=0 → index 不顺手刷派生层（模板问 / 向量）
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mnemo-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("MNEMO_HOME", dir)
	os.Setenv("MNEMO_DB", "")
	// HOME 也要隔离：doctor 的钩子/技能检查走 os.UserHomeDir()，
	// 不隔离就变成"开发机上装了什么，测试结果就是什么"（2026-11-28 撞到：本机技能是旧版 → doctor 报 1 个问题
	// → 两条无关用例失败）。需要真实 HOME 的用例自己 t.Setenv("HOME", …)。
	os.Setenv("HOME", dir)
	for k, v := range map[string]string{
		"MNEMO_MAINT":           "0",
		"MNEMO_AUTODETECT":      "0",
		"MNEMO_REFRESH_DERIVED": "0",
	} {
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// TestTestMainDisablesMaintain TestMain 必须把后台维护钉成关。
//
// 为什么钉（2026-11-27 实测）：这三条一旦漏掉，一次 `go test ./cmd/mnemo` 会留下
// **86 个**脱离进程组的 `mnemo maintain` 孤儿、合计约 600% CPU（≈6 核跑满），
// 表现就是"一改代码整机卡住"。这条用例把"开关在不在"变成 CI 能抓的东西 ——
// 有人删了那几行，测试立刻红，而不是等下次卡死才发现。
func TestTestMainDisablesMaintain(t *testing.T) {
	for _, k := range []string{"MNEMO_MAINT", "MNEMO_AUTODETECT", "MNEMO_REFRESH_DERIVED"} {
		if got := os.Getenv(k); got != "0" {
			t.Fatalf("%s = %q（TestMain 应把它钉成 0，否则测试会 spawn 真实维护子进程）", k, got)
		}
	}
}
