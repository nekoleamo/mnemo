package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInstallInjectHook 注入钩子随二进制走：没 pi 就跳过、已是最新就报最新、手工旧版就提示 --force-hook。
//
// 守的是 2026-11-26 的事故：钩子在用户机器上是一份手工副本，默认指向旧二进制，
// 每轮 spawn 旧构建的维护把库升到 v8、删掉 session_vectors。所以它必须由 setup 安装 + doctor 校验版本。
func TestInstallInjectHook(t *testing.T) {
	home := t.TempDir()
	var buf strings.Builder

	// ① 没有 pi → 跳过，不建目录
	if err := installInjectHook(&buf, home, false, false); err != nil {
		t.Fatalf("没 pi 时不该报错：%v", err)
	}
	if !strings.Contains(buf.String(), "未检测到 pi") {
		t.Fatalf("应说明跳过原因：\n%s", buf.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".pi")); !os.IsNotExist(err) {
		t.Fatal("没 pi 时不该创建 .pi 目录")
	}

	// ② dry-run 不写文件
	piDir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := installInjectHook(&buf, home, true, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "（dry）") {
		t.Fatalf("dry 应只打印：\n%s", buf.String())
	}
	if _, err := os.Stat(hookPath(home)); !os.IsNotExist(err) {
		t.Fatal("dry 不该写文件")
	}

	// ③ 真装 → 内容带版本标记，且二进制解析不再写死 ~/.local/bin
	buf.Reset()
	if err := installInjectHook(&buf, home, false, false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(hookPath(home))
	if err != nil {
		t.Fatalf("钩子没写出来：%v", err)
	}
	if !strings.Contains(string(b), hookVersion) {
		t.Fatalf("钩子缺版本标记（doctor 靠它识别手工旧版）")
	}
	if strings.Contains(string(b), `join(HOME, ".local/bin/mnemo")`) && !strings.Contains(string(b), `: "mnemo"`) {
		t.Fatal("钩子不该把 ~/.local/bin/mnemo 当默认（那是旧构建事故的来源）")
	}
	if !strings.Contains(string(b), "mnemo-hook-version") {
		t.Fatal("模板内容不对")
	}

	// ④ 第二次 install：已是最新，不覆盖（保护用户改动）
	buf.Reset()
	if err := installInjectHook(&buf, home, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "已是最新") {
		t.Fatalf("重复安装应报最新：\n%s", buf.String())
	}

	// ⑤ 手工旧版（去掉标记）→ 提示 --force-hook；带 force 才覆盖
	if err := os.WriteFile(hookPath(home), []byte("// 手工搬的旧版\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := installInjectHook(&buf, home, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "--force-hook") {
		t.Fatalf("手工旧版应提示 --force-hook：\n%s", buf.String())
	}
	if b, _ := os.ReadFile(hookPath(home)); !strings.Contains(string(b), "手工搬的旧版") {
		t.Fatal("不带 --force-hook 不该覆盖用户的文件")
	}
	buf.Reset()
	if err := installInjectHook(&buf, home, false, true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(hookPath(home)); !strings.Contains(string(b), hookVersion) {
		t.Fatal("--force-hook 应覆盖成模板版本")
	}
}

// TestCheckInjectHook doctor 三种状态：未装（info）/ 手工旧版（warn）/ 已装（ok）。
func TestCheckInjectHook(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	warns := 0
	warn := func(f string, a ...any) { warns++; buf.WriteString("WARN " + f + "\n") }
	ok := func(f string, a ...any) { buf.WriteString("OK " + f + "\n") }

	checkInjectHook(&buf, warn, ok, home)
	if !strings.Contains(buf.String(), "未安装") {
		t.Fatalf("没装时应提示：\n%s", buf.String())
	}

	if err := os.MkdirAll(filepath.Dir(hookPath(home)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath(home), []byte("manual\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	checkInjectHook(&buf, warn, ok, home)
	if warns == 0 {
		t.Fatalf("手工旧版应告警：\n%s", buf.String())
	}

	if err := os.WriteFile(hookPath(home), []byte("// "+hookVersion+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	warns = 0
	checkInjectHook(&buf, warn, ok, home)
	if warns != 0 || !strings.Contains(buf.String(), "OK") {
		t.Fatalf("已装应报 ok：\n%s", buf.String())
	}
}

// TestInjectBudgetInSync 注入预算这个数字只许有一个来源。
//
// 2026-11-28 把它从 800 调到 1200 时漏了一处：代码与 pi 钩子都更新了，
// 但**已装的 Claude Code 钩子**仍是 `--budget 800`（doctor 报"指向的二进制/库与当前不同"，
// 文案还指错了方向）。同一天还发现借口写在四处：Go flag、`mnemo-inject.ts` 的 BUDGET、
// Claude Code 钩子命令、测试期望。
//
// 守两件事：
//  1. Go 侧只有 DefaultInjectBudget 一个来源（调用点引用它，不再写字面量）；
//  2. 内嵌的 TS 模板里 `|| "NNN"` 必须与它相等 —— 跨语言没法共享常量，只能靠测试。
func TestInjectBudgetInSync(t *testing.T) {
	if DefaultInjectBudget != 1200 {
		t.Fatalf("默认预算变了（%d）：请同时确认 en-facts/en-holdout/en-80 三套注入基线仍成立，并更新 §98", DefaultInjectBudget)
	}
	// Go 侧不许再出现硬编码的 1200（除了常量定义本身）
	src, err := os.ReadFile("inject.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "--budget 1200"); n > 1 {
		t.Fatalf("inject.go 里还有 %d 处写死的 --budget 1200，应引用 DefaultInjectBudget", n)
	}
	// TS 模板（跨语言：只能靠测试对齐）
	ts, err := os.ReadFile("mnemo-inject.ts")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`|| "%d"`, DefaultInjectBudget)
	if !strings.Contains(string(ts), want) {
		t.Fatalf("mnemo-inject.ts 的 BUDGET 默认值与 DefaultInjectBudget（%d）不一致：找不到 %q",
			DefaultInjectBudget, want)
	}
}

// 模板内容改了就必须能传下去（2026-12-05 踩过）。
//
// v4 那次把 `pi.context.sessionManager` 改成正确的 `ctx.sessionManager`，但版本号没升 →
// setup 永远判"已是最新"，旧副本留在用户机器上 → 注入日志 441 条里只有 1 条带 session，
// "注入采纳率"（D1）因此没法测。这里钉两件事：① 模板必须带当前标记；
// ② 标记对但内容不同也要报"不一致"（不能只信标记）。
func TestInstallInjectHookDetectsContentDrift(t *testing.T) {
	if !strings.Contains(hookTemplate, hookVersion) {
		t.Fatalf("模板里必须带当前版本标记 %q（改了模板就升号）", hookVersion)
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent", "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 标记对、内容被改过（模拟"模板更新了但没升版本"留下的旧副本）
	stale := strings.Replace(hookTemplate, "ctx.sessionManager", "pi.context.sessionManager", 1)
	if stale == hookTemplate {
		t.Fatal("模板里应包含 ctx.sessionManager（版本 v5 的修法）")
	}
	if err := os.WriteFile(hookPath(home), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	if err := installInjectHook(&buf, home, false, false); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "内容与随包版本不同") {
		t.Fatalf("标记对但内容不同时必须报出来（否则旧副本永远留着）：\n%s", out)
	}
	if !strings.Contains(out, "--force-hook") {
		t.Fatalf("要给出可执行的下一步：\n%s", out)
	}
	// --force-hook 之后才真的覆盖
	buf.Reset()
	if err := installInjectHook(&buf, home, false, true); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(hookPath(home))
	if string(got) != hookTemplate {
		t.Fatal("--force-hook 应写回随包模板")
	}
}
