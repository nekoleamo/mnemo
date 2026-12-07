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
	// marker：清扫时靠它把"自己的 Test* 目录"与别的项目区分开（2026-12-08 审查 C2）。
	_ = os.WriteFile(filepath.Join(dir, testDirMarker), []byte("mnemo cmd/mnemo TestMain\n"), 0o644)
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
//
// 两道收紧（2026-12-08 审查 C2）：
//  1. **判活看目录树内最新 mtime**，不是顶层目录的 mtime —— 顶层目录的 mtime 只在
//     "增删直接子项"时变，正在跑的子测试往里写文件时它是老的，于是并发/其他项目的
//     活动目录会被误删（`Test*` 是全机器共用形态，扫的是共享 TMPDIR）。
//  2. 范围只认自己写的：`mnemo-test-home-*` 或含 marker 文件的 `Test*` 目录 ——
//     别的项目也叫 `TestXxx`，一律不碰。
func sweepStaleTestDirs(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-time.Hour)
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, name)
		if !strings.HasPrefix(name, "mnemo-test-home-") {
			// 非 mnemo 自己的目录：必须带 marker 才认（本包 TestMain 会在自建目录里写它）
			if !strings.HasPrefix(name, "Test") || !hasOurMarker(dir) {
				continue
			}
		}
		if newestMTime(dir, 3).After(cutoff) {
			continue // 树里刚有文件被写过 = 还在跑，别删
		}
		_ = os.RemoveAll(dir)
	}
}

// testDirMarker 本包自建测试目录的标记文件（`Test*` 目录不带它就不碰）。
const testDirMarker = ".mnemo-test-dir"

func hasOurMarker(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, testDirMarker))
	return err == nil
}

// newestMTime 目录树内最新 mtime（深度上限 depth，够覆盖 t.TempDir 的层级）。
// 读不到的条目跳过 —— 清扫是尽力而为，不该因为它自己失败而 panic。
func newestMTime(dir string, depth int) time.Time {
	var newest time.Time
	if info, err := os.Stat(dir); err == nil {
		newest = info.ModTime()
	}
	if depth <= 0 {
		return newest
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return newest
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() {
			if t := newestMTime(p, depth-1); t.After(newest) {
				newest = t
			}
			continue
		}
		if info, err := os.Stat(p); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest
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

// TestNewestMTimeLooksInside 清扫判活要看**目录树内**最新 mtime（2026-12-08 审查 C2）。
//
// 顶层目录的 mtime 只在增删直接子项时变；正在跑的测试往里写文件时它是老的。
// 以前按顶层 mtime 判活，于是并发/其他项目的活动目录会被当成残留删掉
// （`Test*` 是全机器共用形态，扫的是共享 TMPDIR）。
func TestNewestMTimeLooksInside(t *testing.T) {
	dir := t.TempDir()
	inner := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(inner, "live.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	// 顶层与中间目录都做成"很老"，只有内层文件是刚写的
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "a"), old, old); err != nil {
		t.Fatal(err)
	}
	if got := newestMTime(dir, 3); time.Since(got) > time.Hour {
		t.Fatalf("应看到内层文件的新 mtime（拿到 %v）", got)
	}
	// 不带 marker 的 Test* 目录不该被认领（别的项目也叫 TestXxx）
	other := filepath.Join(t.TempDir(), "TestOther")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if hasOurMarker(other) {
		t.Fatalf("没有 marker 的目录不该被认领")
	}
}
