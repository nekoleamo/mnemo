package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// testHookDB 测试里渲染进钩子的库路径（真的落盘也不需要真库）。
const testHookDB = "/tmp/mnemo-hook-test.db"

// TestInstallInjectHook 注入钩子随二进制走：没 pi 就跳过、已是最新就报最新、手工旧版就提示 --force-hook。
//
// 守的是 2026-11-26 的事故：钩子在用户机器上是一份手工副本，默认指向旧二进制，
// 每轮 spawn 旧构建的维护把库升到 v8、删掉 session_vectors。所以它必须由 setup 安装 + doctor 校验版本。
func TestInstallInjectHook(t *testing.T) {
	home := t.TempDir()
	var buf strings.Builder

	// ① 没有 pi → 跳过，不建目录
	if err := installInjectHook(&buf, home, testHookDB, false, false); err != nil {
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
	if err := installInjectHook(&buf, home, testHookDB, true, false); err != nil {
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
	if err := installInjectHook(&buf, home, testHookDB, false, false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(hookPath(home))
	if err != nil {
		t.Fatalf("钩子没写出来：%v", err)
	}
	if !strings.Contains(string(b), hookVersion) {
		t.Fatalf("钩子缺版本标记（doctor 靠它识别手工旧版）")
	}
	if strings.Contains(string(b), "Working/proj") {
		t.Fatal("钩子不该写死任何仓库路径（那是 v5 及以前的事故来源）")
	}
	if hookRenderedBin(string(b)) == "" {
		t.Fatal("钩子里的二进制应被渲染成安装位绝对路径")
	}
	if !strings.Contains(string(b), "mnemo-hook-version") {
		t.Fatal("模板内容不对")
	}

	// ④ 第二次 install：已是最新，不覆盖（保护用户改动）
	buf.Reset()
	if err := installInjectHook(&buf, home, testHookDB, false, false); err != nil {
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
	if err := installInjectHook(&buf, home, testHookDB, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "--force-hook") {
		t.Fatalf("手工旧版应提示 --force-hook：\n%s", buf.String())
	}
	if b, _ := os.ReadFile(hookPath(home)); !strings.Contains(string(b), "手工搬的旧版") {
		t.Fatal("不带 --force-hook 不该覆盖用户的文件")
	}
	buf.Reset()
	if err := installInjectHook(&buf, home, testHookDB, false, true); err != nil {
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

	checkInjectHook(&buf, warn, ok, home, testHookDB)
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
	checkInjectHook(&buf, warn, ok, home, testHookDB)
	if warns == 0 {
		t.Fatalf("手工旧版应告警：\n%s", buf.String())
	}

	// 已是最新：必须是**渲染过**的内容（v6 起钩子里带绝对路径），且那个二进制版本与本进程一致。
	fakeBin := filepath.Join(t.TempDir(), "mnemo")
	script := "#!/bin/sh\necho \"" + selfVersionLine() + "\"\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath(home), []byte(renderHookTemplate(fakeBin, testHookDB)), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	warns = 0
	checkInjectHook(&buf, warn, ok, home, testHookDB)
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
	if err := installInjectHook(&buf, home, testHookDB, false, false); err != nil {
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
	if err := installInjectHook(&buf, home, testHookDB, false, true); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(hookPath(home))
	if string(got) != renderHookTemplate(resolveInstallBin(home), testHookDB) {
		t.Fatal("--force-hook 应写回随包模板")
	}
}

// TestHookRendersInstallBin 用仓库 dev 构建跑 setup 时，写进配置的必须是**安装位**路径。
//
// 守的是 2026-12-06 的实测：仓库 dev 构建跑一次 setup 就把自己的路径钉进钩子/MCP 配置，
// 仓库一挪/一删，每轮注入当轮全断；MCP 至今指 v0.4.4 也源于此。
func TestHookRendersInstallBin(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	fake := filepath.Join(binDir, "mnemo")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	if got := resolveInstallBin(home); got != fake {
		t.Fatalf("解析顺序应是 PATH 优先（拿到 %q，期望 %q）", got, fake)
	}
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	if err := installInjectHook(&buf, home, testHookDB, false, false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(hookPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if got := hookRenderedBin(string(b)); got != fake {
		t.Fatalf("钩子里的二进制应是安装位 %q，实际 %q", fake, got)
	}
	if strings.Contains(string(b), "__MNEMO_BIN__") || strings.Contains(string(b), "__MNEMO_DB__") {
		t.Fatal("装出去的钩子不该残留占位符")
	}
	if got := hookRenderedConst(string(b), "RENDERED_DB"); got != testHookDB {
		t.Fatalf("库路径也应渲染（拿到 %q）", got)
	}
	// 未渲染的模板必须仍是合法 TS（占位符在字符串字面量里）：结构不能被渲染改动
	if strings.Count(renderHookTemplate("/x/mnemo", "/x/a.db"), "\n") != strings.Count(hookTemplate, "\n") {
		t.Fatal("渲染不该增删行")
	}
}

// TestCheckInjectHookVersionDrift 钩子里跑的二进制版本与本进程不同 → doctor 必须报 ⚠。
//
// v6 之前模板写死的是仓库路径，钩子与 doctor 各看一边，版本漂移永远报不出来。
func TestCheckInjectHookVersionDrift(t *testing.T) {
	home := t.TempDir()
	oldBinDir := t.TempDir()
	oldBin := filepath.Join(oldBinDir, "mnemo")
	script := "#!/bin/sh\necho \"mnemo v0.4.4 (schema v19)\"\n"
	if err := os.WriteFile(oldBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent", "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath(home), []byte(renderHookTemplate(oldBin, testHookDB)), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	warns := 0
	warn := func(f string, a ...any) { warns++; buf.WriteString("WARN " + fmt.Sprintf(f, a...) + "\n") }
	ok := func(f string, a ...any) { buf.WriteString("OK " + fmt.Sprintf(f, a...) + "\n") }
	checkInjectHook(&buf, warn, ok, home, testHookDB)
	if warns == 0 {
		t.Fatalf("钩子里的二进制版本与本进程不同时应告警：\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "v0.4.4") {
		t.Fatalf("告警要写明钩子里跑的版本：\n%s", buf.String())
	}
}

// TestCheckEntryChainTable doctor 的入口对照表：四处入口各一行，开发构建只提示不告警。
//
// 开发期跑 doctor 的是仓库构建（version=0.0.1-dev），它本来就不在真机链路上 ——
// 这时比对版本只会天天报"不一致"，等于把体检变成"看一眼就关掉"。发版构建才比对。
func TestCheckEntryChainTable(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	fake := filepath.Join(binDir, "mnemo")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \""+selfVersionLine()+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent", "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath(home), []byte(renderHookTemplate(fake, testHookDB)), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	warn := func(f string, a ...any) { buf.WriteString("WARN " + fmt.Sprintf(f, a...) + "\n") }
	ok := func(f string, a ...any) { buf.WriteString("OK " + fmt.Sprintf(f, a...) + "\n") }

	// ① 开发构建（测试进程本身）：只给表 + 一句提示，不算问题
	checkEntryChain(&buf, warn, ok, home, testHookDB)
	out := buf.String()
	if strings.Contains(out, "WARN") {
		t.Fatalf("开发构建不该计入问题数：\n%s", out)
	}
	if !strings.Contains(out, "开发构建") || !strings.Contains(out, "注入钩子") {
		t.Fatalf("应打印入口对照表与开发构建提示：\n%s", out)
	}

	// ② 换成"发版构建"的版本号：钩子指 v0.4.4、本进程 v0.9.9 → 必须报 ⚠ 并给出修复命令
	old := version
	version = "v0.9.9"
	defer func() { version = old }()
	oldBin := filepath.Join(t.TempDir(), "mnemo")
	if err := os.WriteFile(oldBin, []byte("#!/bin/sh\necho \"mnemo v0.4.4 (schema v19)\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath(home), []byte(renderHookTemplate(oldBin, testHookDB)), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	checkEntryChain(&buf, warn, ok, home, testHookDB)
	out = buf.String()
	if !strings.Contains(out, "WARN") || !strings.Contains(out, "v0.4.4") {
		t.Fatalf("入口版本不一致必须报 ⚠：\n%s", out)
	}
	if !strings.Contains(out, "mnemo setup --force-hook") {
		t.Fatalf("要给出可执行的修复命令：\n%s", out)
	}
}

// TestInstallBinFromEnvSelf 显式指定安装位时不该报"找不到安装位"（2026-12-09 实测 v0.5.5 安装）。
//
// `install.sh` 的调用形态是 `MNEMO_SETUP_BIN=$PREFIX/mnemo $PREFIX/mnemo setup` ——
// self == exe 是预期的（我们在跑刚装好的那份），但 installBinIsSelf 只看"是否回退到本进程"，
// 于是每次安装都打一条假警告。
func TestInstallBinFromEnvSelf(t *testing.T) {
	self, err := os.Executable()
	if err != nil || self == "" {
		t.Skip("拿不到本进程路径")
	}
	t.Setenv("MNEMO_SETUP_BIN", self)
	if !installBinFromEnv() {
		t.Fatal("显式指定时 installBinFromEnv 必须为真")
	}
	// 没有环境变量、也没有安装位时，两条判据都应指向"是自指"
	t.Setenv("MNEMO_SETUP_BIN", "")
	t.Setenv("MNEMO_BIN", "")
	if installBinFromEnv() {
		t.Fatal("没指定时不该为真")
	}
}

// TestInstallBinResolvedBrew 用 brew 装好后跑的就是安装位：不该报"找不到安装位"。
//
// 2026-12-09 实测：`brew install null_593_5354/mnemo/mnemo` 之后 `mnemo setup --dry` 仍打印
// 「⚠ 找不到安装位（PATH 与 ~/.local/bin 都没有 mnemo）…会指向当前进程 <brew 路径>」——
// 它指的正是安装位。旧判据是 `installBinIsSelf(exe) && !installBinFromEnv()`，把
// "解析结果 == 当前进程" 当成"没找到安装位"，而装好之后这两者必然相同。
func TestInstallBinResolvedBrew(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MNEMO_SETUP_BIN", "")
	t.Setenv("MNEMO_BIN", "")

	// 1) PATH 里有 mnemo（brew / 手工装进任何前缀都属于这种）→ 已解析
	d := t.TempDir()
	bin := filepath.Join(d, "mnemo")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", d)
	if !installBinResolved(home) {
		t.Fatal("PATH 里有 mnemo 时必须算已解析（否则 brew 安装会打假警告）")
	}

	// 2) PATH 里没有、~/.local/bin 也没有 → 未解析（这才该警告）
	t.Setenv("PATH", t.TempDir())
	if installBinResolved(home) {
		t.Fatal("一个安装位都没有时不该算已解析")
	}

	// 3) ~/.local/bin/mnemo 存在（install.sh 的落点）→ 已解析
	local := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "mnemo"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !installBinResolved(home) {
		t.Fatal("~/.local/bin/mnemo 存在时必须算已解析")
	}
}

// TestInjectMarkWhenSessionAttributed P3：带 --session（可归属到会话）的注入在块末尾追加
// `#m:<会话短id>:<seq>` 判别片段；无会话归属（cli 手动跑/评测）输出逐字节不变。
func TestInjectMarkWhenSessionAttributed(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	run := func(args ...string) string {
		t.Helper()
		cmd := rootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetIn(strings.NewReader("沙箱里跑构建脚本总失败\n"))
		cmd.SetArgs(append([]string{"inject", "--db", dbPath}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("inject: %v\n%s", err, buf.String())
		}
		return buf.String()
	}
	withSession := run("--session", "01cli0000-aaaa-bbbb-cccc-dddddddddddd")
	if !strings.Contains(withSession, "\n#m:01cli000:1\n") {
		t.Fatalf("带会话的注入应追加判别片段 #m:01cli000:1：\n%q", withSession)
	}
	if !strings.HasSuffix(withSession, "\n") {
		t.Fatalf("注入块应以换行结尾：%q", withSession)
	}
	// 无会话归属：不追加判别片段（adopt 判不了，加了只会挤预算）
	noSession := run()
	if strings.Contains(noSession, "#m:") {
		t.Fatalf("无会话归属的注入不该带判别片段：\n%q", noSession)
	}
	// 片段能被 adopt 侧认出来（keys 里有它 → 计入分母）
	keys := store.InjectKeys(withSession, 6)
	found := false
	for _, k := range keys {
		if k == "#m:01cli000:1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("判别片段没进 InjectKeys：%v", keys)
	}
}

// TestInjectSessionStartEnvelope P2：`--hook session_start` 的 stdout 必须是 Claude Code 的
// hookSpecificOutput JSON 信封（字段齐全、additionalContext 是纯文本注入块）；
// per_turn 仍是纯文本（契约不变）。
func TestInjectSessionStartEnvelope(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	run := func(args ...string) string {
		t.Helper()
		cmd := rootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetIn(strings.NewReader("沙箱里跑构建脚本总失败\n"))
		cmd.SetArgs(append([]string{"inject", "--db", dbPath}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("inject: %v\n%s", err, buf.String())
		}
		return buf.String()
	}
	out := run("--hook", "session_start", "--session", "01cli0000-aaaa-bbbb-cccc-dddddddddddd")
	var env struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("session_start 输出不是合法 JSON 信封：%v\n%q", err, out)
	}
	if env.HookSpecificOutput.HookEventName != "SessionStart" {
		t.Fatalf("hookEventName = %q，期望 SessionStart", env.HookSpecificOutput.HookEventName)
	}
	if !strings.Contains(env.HookSpecificOutput.AdditionalContext, "历史记忆") ||
		!strings.Contains(env.HookSpecificOutput.AdditionalContext, "#m:01cli000:") {
		t.Fatalf("additionalContext 缺少注入块/判别片段：%q", env.HookSpecificOutput.AdditionalContext)
	}
	// per_turn 不变：纯文本，不是 JSON
	pt := run("--hook", "per_turn", "--session", "01cli0000-aaaa-bbbb-cccc-dddddddddddd")
	if strings.HasPrefix(strings.TrimSpace(pt), "{") || !strings.Contains(pt, "历史记忆") {
		t.Fatalf("per_turn 应保持纯文本：%q", pt)
	}
	// 空命中（随机串）在 session_start 下也零输出（不能吐空信封）
	cmd := rootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetIn(strings.NewReader("zzq123不存在的词zzq\n"))
	cmd.SetArgs([]string{"inject", "--db", dbPath, "--hook", "session_start"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "" {
		t.Fatalf("无命中时 session_start 应零输出：%q", buf.String())
	}
}
