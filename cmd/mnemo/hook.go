package main

import (
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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
const hookVersion = "mnemo-hook-version: 4"

// hookPath pi 的扩展目录（不存在 = 这台机器没装 pi）。
func hookPath(home string) string {
	return filepath.Join(home, ".pi", "agent", "extensions", "mnemo-inject.ts")
}

// installInjectHook 把钩子装进 pi 的 extensions 目录。
//
// 三条规矩：
//  1. 没装 pi（`~/.pi/agent` 不存在）就跳过，不创建目录；
//  2. 已存在且**带版本标记** → 不覆盖（用户的改动不该被 setup 悄悄抹掉），只报告；
//  3. 已存在但**没有版本标记**（手工搬的旧版）→ 提示用 --force-hook 覆盖，
//     因为那种副本正是"指向旧二进制"的来源。
func installInjectHook(out io.Writer, home string, dry, force bool) error {
	piDir := filepath.Join(home, ".pi", "agent")
	if st, err := os.Stat(piDir); err != nil || !st.IsDir() {
		fmt.Fprintln(out, "注入钩子：未检测到 pi（跳过；其它 harness 用 MCP 工具 mnemo(mode=recall)）")
		return nil
	}
	target := hookPath(home)
	cur, err := os.ReadFile(target)
	switch {
	case err == nil && !force:
		if strings.Contains(string(cur), hookVersion) {
			fmt.Fprintf(out, "注入钩子：%s 已是最新（%s）\n", target, hookVersion)
			return nil
		}
		fmt.Fprintf(out, "⚠ 注入钩子 %s 是**手工旧版**（没有 %s）→ 用 mnemo setup --force-hook 换成随二进制发布的版本\n",
			target, hookVersion)
		return nil
	case err != nil && !os.IsNotExist(err):
		return err
	}
	if dry {
		fmt.Fprintf(out, "（dry）会写入注入钩子 %s（%s）\n", target, hookVersion)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(target, []byte(hookTemplate), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "注入钩子：已写入 %s（每轮自动注入，MNEMO_INJECT=0 关）\n", target)
	fmt.Fprintln(out, "  ⤷ 钩子里的二进制解析：MNEMO_BIN → 仓库/安装路径 → PATH 里的 mnemo（必须与库同 schema）")
	return nil
}

// checkInjectHook doctor 用：pi 在、但钩子没装或是旧手工版时提示。
func checkInjectHook(out io.Writer, warn func(string, ...any), ok func(string, ...any), home string) {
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
	ok("注入钩子已安装（%s）", hookVersion)
}
