package main

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// hookTemplate pi 的注入钩子（每轮把 mnemo 召回压成 ≤1200 B 塞进上下文）。
//
// 为什么要装它（而不是让用户自己去搬文件）："不叫也会来"的一半价值在钩子，
// 而 mnemo 之前只在 README 里写"把 mnemo-inject.ts 放进 extensions 目录" ——
// 那个文件在用户机器上是一份**手工复制**的副本，默认还指向旧二进制
// （2026-11-26 的事故：旧构建每轮 spawn 维护，把库升到 v8、删了 session_vectors）。
// 现在它随二进制走：`mnemo setup` 写出来、doctor 检查版本。
//
//go:embed mnemo-inject.ts
var hookTemplate string

// hookVersion 模板里的版本标记（doctor 用它判断"装的是不是旧手工版"）。
//
// ⚠ 改模板内容就要升这个号（2026-12-05 踩过）：v4 那次把 `pi.context.sessionManager`
// 改成正确的 `ctx.sessionManager`，但**忘了升版本**，于是 `setup` 一直判"已是最新"，
// 旧副本永远留在用户机器上 —— 后果是注入日志 441 条里只有 1 条带 session，
// "注入采纳率"（D1）因此根本没法测。内容变了而版本没变，等于给自己造第二个假开关。
// 除了升号，installInjectHook 还会比对**内容**（见下），两道一起兜。
//
// v6（2026-12-06）：二进制/库路径不再写死某个仓库布局，改由 setup 渲染成安装位绝对路径。
// v7（2026-12-06）：注入时传 `--hook per_turn`（不传的话 inject_log.hook 恒为 session_start，
// "会话开头那次"与"每轮那次"的采纳率就永远分不开）。
// v8（2027-01-01）：模板新增 MNEMO_INJECT_AUTO 实验预算开关（effectiveBudget，默认关），
// 模板内容变了必须同提交升号（否则 setup/doctor 把旧副本永远判"最新"）。
const hookVersion = "mnemo-hook-version: 8"

// 模板里的两个占位符：setup 渲染时替换成安装位的绝对路径。
//
// 为什么要渲染而不是让钩子自己猜（2026-12-06 实测）：模板里曾写死
// `~/Documents/Working/<某项目>/bin/mnemo`（别的机器的布局）→ 本机不存在 → 退到 PATH 里的
// v0.4.4 旧构建 → 三个入口跑三个不同二进制，而测量全在 dev 构建上跑。
const (
	hookBinPlaceholder = "__MNEMO_BIN__"
	hookDBPlaceholder  = "__MNEMO_DB__"
)

// hookPath pi 的扩展目录（不存在 = 这台机器没装 pi）。
func hookPath(home string) string {
	return filepath.Join(home, ".pi", "agent", "extensions", "mnemo-inject.ts")
}

// resolveInstallBin 真机唯一入口 = 安装位。
//
// 解析顺序：MNEMO_SETUP_BIN（install.sh 显式传的安装位）→ MNEMO_BIN → PATH 里的 mnemo
// → ~/.local/bin/mnemo → 本进程（os.Executable 兜底）。
// 为什么不直接 os.Executable（2026-12-06 实测的坑）：仓库里的 dev 构建跑一次 setup 就会
// 把自己的路径写进钩子与 MCP 配置，MCP 至今指 v0.4.4 就是这么来的 —— 之后真机每轮注入
// 用的是仓库路径，仓库一挪/一删，记忆链路当轮全断。
// 开发期要用仓库构建，正确姿势是显式 `export MNEMO_BIN=<仓库>/bin/mnemo`，不改真机配置。
func resolveInstallBin(home string) string {
	// 显式指定优先：装到 --prefix 时 PATH 与 ~/.local/bin 可能都还没有那个路径，
	// 光靠下面的顺序会把真机配置指到另一个（旧）二进制上（2026-12-08 审查）。
	for _, envKey := range []string{"MNEMO_SETUP_BIN", "MNEMO_BIN"} {
		if p := strings.TrimSpace(os.Getenv(envKey)); p != "" {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	if p, err := exec.LookPath("mnemo"); err == nil {
		if abs, aerr := filepath.Abs(p); aerr == nil {
			return abs
		}
		return p
	}
	local := filepath.Join(home, ".local", "bin", "mnemo")
	if st, err := os.Stat(local); err == nil && !st.IsDir() {
		return local
	}
	if self, err := os.Executable(); err == nil && self != "" {
		return self
	}
	return "mnemo"
}

// installBinFromEnv 安装位是不是调用方**显式指定**的（MNEMO_SETUP_BIN / MNEMO_BIN）。
//
// 为什么要它：`install.sh` 正是这么干的 —— `MNEMO_SETUP_BIN="$PREFIX/mnemo" "$PREFIX/mnemo" setup`。
// 这时 self == exe 是**预期的**（我们在跑刚装好的那份），但 installBinIsSelf 只看"是否回退到本进程"，
// 于是每次安装都会打一条「⚠ 找不到安装位」的假警告（2026-12-09 实测：v0.5.5 安装时命中）。
func installBinFromEnv() bool {
	for _, envKey := range []string{"MNEMO_SETUP_BIN", "MNEMO_BIN"} {
		if strings.TrimSpace(os.Getenv(envKey)) != "" {
			return true
		}
	}
	return false
}

// installBinResolved 是不是**真有一个安装位**（显式指定 / PATH 里能找到 / ~/.local/bin 里有）。
//
// 为什么要单独判：兜底到 os.Executable 时写进真机配置的可能是仓库里的 dev 构建，
// 这是"仓库一挪记忆链路全断"的来路，调用方必须能看见并出警告（2026-12-08 审查）。
//
// 但**不能拿"解析结果 == 当前进程"当"没找到安装位"**（2026-12-09 实测踩到）：
// 用 brew / install.sh 装好之后，跑的就是那份安装位，self == exe 是正常的;
// 以前这种情况会打一条「⚠ 找不到安装位…会指向当前进程」的假警告，而它指的正是安装位本身。
func installBinResolved(home string) bool {
	if installBinFromEnv() {
		return true
	}
	if _, err := exec.LookPath("mnemo"); err == nil {
		return true
	}
	if st, err := os.Stat(filepath.Join(home, ".local", "bin", "mnemo")); err == nil && !st.IsDir() {
		return true
	}
	return false
}

// renderHookTemplate 把模板里的占位符换成安装位/库的绝对路径（Go 侧唯一注入点）。
//
// 路径统一转成 `/`：Node 的 fs 在 Windows 上也吃正斜杠，这样 JS 字符串里不会出现
// 反斜杠转义 —— 渲染出来的内容因此可逆、可逐字比较（doctor 要靠这个判断"是不是最新"）。
func renderHookTemplate(bin, dbPath string) string {
	return strings.NewReplacer(
		hookBinPlaceholder, strings.ReplaceAll(filepath.ToSlash(bin), `"`, `\"`),
		hookDBPlaceholder, strings.ReplaceAll(filepath.ToSlash(dbPath), `"`, `\"`),
	).Replace(hookTemplate)
}

// hookRenderedConst 从未装的钩子里读出渲染进去的常量（RENDERED_BIN / RENDERED_DB）；
// 未渲染/解析不到返回空串。
func hookRenderedConst(content, name string) string {
	re := regexp.MustCompile(`(?m)^const ` + name + ` = "([^"]*)";?\s*$`)
	if m := re.FindStringSubmatch(content); len(m) == 2 && !strings.HasPrefix(m[1], "__") {
		return m[1]
	}
	return ""
}

// hookRenderedBin 取已装钩子里的二进制路径（doctor 对照用）。
func hookRenderedBin(content string) string { return hookRenderedConst(content, "RENDERED_BIN") }

// selfVersionLine 本进程的版本行（与 `mnemo version` 首行同格式）。
func selfVersionLine() string {
	return fmt.Sprintf("mnemo %s (schema v%d)", version, store.SchemaVersion)
}

// binVersionLine 跑一次 `<bin> version` 拿首行；不存在/不可执行返回空串。
//
// 有超时：要问的是"这个路径上跑的是哪个版本"，不是"这个二进制能不能卡住我"。
func binVersionLine(bin string) string {
	if bin == "" || !strings.ContainsAny(bin, `/\`) {
		return "" // 裸名字不探（会在 PATH 上问一圈，答案与 PATH 那一格重复）
	}
	// 5 秒而不是 2 秒：机器在跑评测（或 launchd 抢 CPU）时，一次 shell 脚本启动就能超 2 秒，
	// 而这条只影响"告警里说不说得清版本"，宁可等一下也不要在体检里编一个"版本取不到"。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0])
}

// installInjectHook 把钩子装进 pi 的 extensions 目录。
//
// 三条规矩：
//  1. 没装 pi（`~/.pi/agent` 不存在）就跳过，不创建目录；
//  2. 已存在且**带版本标记** → 不覆盖（用户的改动不该被 setup 悄悄抹掉），只报告；
//  3. 已存在但**没有版本标记**（手工搬的旧版）→ 提示用 --force-hook 覆盖，
//     因为那种副本正是"指向旧二进制"的来源。
func installInjectHook(out io.Writer, home, dbPath string, dry, force bool) error {
	piDir := filepath.Join(home, ".pi", "agent")
	if st, err := os.Stat(piDir); err != nil || !st.IsDir() {
		fmt.Fprintln(out, "注入钩子：未检测到 pi（跳过；其它 harness 用 MCP 工具 mnemo(mode=recall)）")
		return nil
	}
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	bin := resolveInstallBin(home)
	body := renderHookTemplate(bin, dbPath)
	target := hookPath(home)
	cur, err := os.ReadFile(target)
	switch {
	case err == nil && !force:
		// 两道判据：标记对 **且** 内容与随包模板一致。
		// 只认标记的那一版出过事故（见 hookVersion 注释）：模板改了没升号 → 永远判"最新"。
		if strings.TrimSpace(string(cur)) == strings.TrimSpace(body) {
			fmt.Fprintf(out, "注入钩子：%s 已是最新（%s）\n", target, hookVersion)
			return nil
		}
		if strings.Contains(string(cur), hookVersion) {
			fmt.Fprintf(out, "⚠ 注入钩子 %s 的版本标记是 %s，但**内容与随包版本不同**（模板改过？）→ 用 mnemo setup --force-hook 同步\n",
				target, hookVersion)
			return nil
		}
		fmt.Fprintf(out, "⚠ 注入钩子 %s 是**手工旧版**（没有 %s）→ 用 mnemo setup --force-hook 换成随二进制发布的版本\n",
			target, hookVersion)
		return nil
	case err != nil && !os.IsNotExist(err):
		return err
	}
	if dry {
		fmt.Fprintf(out, "（dry）会写入注入钩子 %s（%s · 二进制 %s）\n", target, hookVersion, bin)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "注入钩子：已写入 %s（每轮自动注入，MNEMO_INJECT=0 关）\n", target)
	fmt.Fprintf(out, "  ⤷ 钩子里的二进制：%s（安装位；MNEMO_BIN 可临时覆盖）· 库 %s\n", bin, dbPath)
	return nil
}

// checkInjectHook doctor 用：pi 在、但钩子没装 / 是旧手工版 / 里面的二进制与当前版本不一致时提示。
func checkInjectHook(out io.Writer, warn func(string, ...any), ok func(string, ...any), home, dbPath string) {
	piDir := filepath.Join(home, ".pi", "agent")
	if st, err := os.Stat(piDir); err != nil || !st.IsDir() {
		return
	}
	target := hookPath(home)
	b, err := os.ReadFile(target)
	if os.IsNotExist(err) {
		fmt.Fprintf(out, "· 注入钩子未安装（pi 存在但没有 %s）→ mnemo setup（装上才能做到不叫也会来）\n", target)
		return
	}
	if err != nil {
		return
	}
	if !strings.Contains(string(b), hookVersion) {
		warn("注入钩子 %s 是手工旧版（缺 %s）：里面的二进制可能和库的 schema 不一致 → mnemo setup --force-hook",
			target, hookVersion)
		return
	}
	// 版本标记对，不代表里面跑的二进制对（v6 之前模板写死的是仓库路径）。
	hb := hookRenderedBin(string(b))
	if hb == "" {
		warn("注入钩子 %s 里没有渲染好的二进制路径 → mnemo setup --force-hook", target)
		return
	}
	if got, want := binVersionLine(hb), selfVersionLine(); got != "" && got != want {
		warn("注入钩子跑的二进制 %s 是 %q，当前运行的是 %q → mnemo setup --force-hook（或把安装位换成对应版本）",
			hb, got, want)
		return
	}
	ok("注入钩子已安装（%s · 二进制 %s）", hookVersion, hb)
}
