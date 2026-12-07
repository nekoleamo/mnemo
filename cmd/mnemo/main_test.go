package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	// 1) 先摘掉开发机 shell 里常驻的 MNEMO_*（必须在下面设自己的变量之前）：
	// 它们直接改写体检结论。2026-12-08 撞到：.zshrc 里 export 着 MNEMO_RERANK_URL，
	// 测试库默认档位是 base → doctor 报两条⚠（“rerank-local 开着但 base 档一次都不会跑”、
	// “配了 URL 但档位是 base”）→ 8 个 doctor 用例集体变红；
	// `env -u MNEMO_RERANK_URL go test` 立刻全绿。需要 env 的用例自己 t.Setenv
	// （t.Setenv 优先级在进程 env 之上）。
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "MNEMO_") {
			os.Unsetenv(k)
		}
	}
	sharedTmp := os.TempDir()
	dir, err := os.MkdirTemp("", "mnemo-test-home-")
	if err != nil {
		panic(err)
	}
	// 2) TMPDIR 也钉到测试根下：t.TempDir() 建在 `$TMPDIR/TestXxx<n>`，过去直接落在
	// 共享 /var/folders/.../T 里，一旦测试进程被 Ctrl-C / -timeout kill，TestMain 不返回、
	// 子目录也就没人清 —— 2026-12-08 实测累积了 4.5 万个 Test*/mnemo-test-home-*（29 GB）。
	// 钉进来之后，下面那一次 RemoveAll(dir) 连所有 t.TempDir 一起清掉。
	tmpRoot := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		panic(err)
	}
	os.Setenv("TMPDIR", tmpRoot)
	// 被 kill 的那一版根目录还是会漏，这里顺手扫掉共享 TMPDIR 里 1 小时不动的旧残留。
	sweepStaleTestDirs(sharedTmp)
	os.Setenv("MNEMO_HOME", dir)
	os.Setenv("MNEMO_DB", "")
	// 3) HOME 也要隔离：doctor 的钩子/技能检查走 os.UserHomeDir()，
	// 不隔离就变成“开发机上装了什么，测试结果就是什么”（2026-11-28 撞到：本机技能是旧版 → doctor 报 1 个问题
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

// sweepStaleTestDirs 清掉共享 TMPDIR 里上一轮被 kill 的 Go 测试残留目录。
// 只动 `Test*` 和 `mnemo-test-home-*`，且要求 1 小时没被碰过 —— 正在跑的并发测试进程
// 刚写过的目录 mtime 是新的，不会被误删。
func sweepStaleTestDirs(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-time.Hour)
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !(strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "mnemo-test-home-")) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(root, name))
	}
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
