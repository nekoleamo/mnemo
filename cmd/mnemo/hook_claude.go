package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Claude Code 的注入钩子（UserPromptSubmit）。
//
// 为什么要有它：pi 的钩子是 extensions 目录里的一份 TS 副本，Claude Code 没有这个概念，
// 它只有 `settings.json` 里的 hooks（shell 命令 + stdin JSON）。早先那套系统退役时钩子被摘掉，
// 于是"不叫也会来"在 Claude Code 里直接消失了 —— 只剩模型主动调 MCP，实测大部分轮次不会调。
//
// 形状（Claude Code 的约定）：
//
//	{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"…"}]}]}}
//
// 命令把自己的 stdout 当上下文加进去，非 0 退出则丢弃 —— 所以 `mnemo inject` 天然适配
// （无命中输出 0 字节）。**不让用户装 jq**：读 JSON 取 prompt 由 mnemo 自己做（--stdin-json）。

// claudeHookMarker 用来识别"这条钩子是我们写的"（升级时按它去重，不碰用户自己的钩子）。
//
// 注意不要带前导空格：命令里的二进制路径是 `…/bin/mnemo inject`，前面是斜杠不是空格
// （2026-11-27 踩过：marker 写成 " mnemo inject " 匹配不上，setup 每跑一次就多写一条钩子）。
const claudeHookMarker = "mnemo inject --db"

// claudeSettingsPath Claude Code 的用户级设置（hooks 在这里）。
func claudeSettingsPath(home string) string {
	return filepath.Join(home, ".claude", "settings.json")
}

// claudeHookCommand 要写进 settings.json 的那条命令。
//
// 三个路径都必须绝对：钩子是在 harness 的 cwd 里跑的（跟 MCP 那条幽灵库同一个坑）。
func claudeHookCommand(exe, dbPath string) string {
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	// --hook per_turn：这条钩子挂在 UserPromptSubmit 上，每轮都触发（不是会话开头那一次）。
	// 不传它，inject_log.hook 就恒为 session_start，"两种时机的采纳率"永远分不开。
	return fmt.Sprintf("%s inject --db %s --budget %d --hook per_turn --stdin-json prompt",
		exe, dbPath, DefaultInjectBudget)
}

// mergeClaudeHook 把注入钩子合并进 settings.json（幂等）。
//
// 四条规矩与 MCP 那条一致：
//   - 文件解析不了 → 一个字节都不动，把错误报出来；
//   - 已经有指向同一命令的钩子 → 不改（重复 setup 不产生 diff）；
//   - 有旧版 mnemo 钩子（命令变了，如二进制路径变了）→ 替换，不留两条；
//   - 改之前备份 .mnemo.bak。
func mergeClaudeHook(path, command string) (changed bool, backup string, err error) {
	root := map[string]any{}
	raw, rerr := os.ReadFile(path)
	switch {
	case rerr == nil:
		if len(strings.TrimSpace(string(raw))) > 0 {
			if e := json.Unmarshal(raw, &root); e != nil {
				return false, "", fmt.Errorf("解析 %s: %w（不动它）", path, e)
			}
		}
	case !os.IsNotExist(rerr):
		return false, "", rerr
	}

	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	groups, _ := hooks["UserPromptSubmit"].([]any)

	type hookCmd = map[string]any
	want := hookCmd{"type": "command", "command": command}

	found, dropped := false, false
	out := make([]any, 0, len(groups)+1)
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			out = append(out, g)
			continue
		}
		list, _ := gm["hooks"].([]any)
		keep := make([]any, 0, len(list))
		for _, h := range list {
			hm, ok := h.(map[string]any)
			cmd, _ := hm["command"].(string)
			if !ok || !strings.Contains(cmd, claudeHookMarker) {
				keep = append(keep, h) // 用户自己的钩子：原样留着
				continue
			}
			// 是我们的钩子：第一条命令一致的沿用，其余（重复/旧路径）丢掉
			if cmd == command && !found {
				found = true
				keep = append(keep, h)
				continue
			}
			dropped = true
		}
		if len(keep) > 0 {
			gm["hooks"] = keep
			out = append(out, gm)
		}
	}
	if found && !dropped {
		return false, "", nil // 已就位且没有多余条目：一个字节都不改
	}
	if !found {
		out = append(out, map[string]any{"hooks": []any{want}})
	}
	if hooks == nil {
		hooks = map[string]any{}
	}
	hooks["UserPromptSubmit"] = out
	root["hooks"] = hooks

	buf, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, "", err
	}
	buf = append(buf, '\n')
	if rerr == nil {
		backup = path + ".mnemo.bak"
		if err := os.WriteFile(backup, raw, 0o600); err != nil {
			return false, "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, "", err
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		return false, "", err
	}
	return true, backup, nil
}

// installClaudeHook 给 Claude Code 装注入钩子（没装 Claude Code 就跳过）。
func installClaudeHook(out io.Writer, home, dbPath, exe string, dry bool) error {
	if st, err := os.Stat(filepath.Join(home, ".claude")); err != nil || !st.IsDir() {
		return nil // 没装 Claude Code：不创建目录
	}
	path := claudeSettingsPath(home)
	cmd := claudeHookCommand(exe, dbPath)
	if dry {
		fmt.Fprintf(out, "（dry）会向 %s 写入 UserPromptSubmit 钩子：%s\n", path, cmd)
		return nil
	}
	changed, backup, err := mergeClaudeHook(path, cmd)
	if err != nil {
		return err
	}
	switch {
	case changed && backup != "":
		fmt.Fprintf(out, "注入钩子（Claude Code）：已写入 %s（备份 %s）\n", path, backup)
	case changed:
		fmt.Fprintf(out, "注入钩子（Claude Code）：已写入 %s\n", path)
	default:
		fmt.Fprintf(out, "注入钩子（Claude Code）：已是最新（%s）\n", path)
	}
	return nil
}

// checkClaudeHook doctor 用：装了 Claude Code 但没钩子时提示一句。
func checkClaudeHook(out io.Writer, ok func(string, ...any), home, dbPath, exe string) {
	if st, err := os.Stat(filepath.Join(home, ".claude")); err != nil || !st.IsDir() {
		return
	}
	path := claudeSettingsPath(home)
	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(out, "· Claude Code 注入钩子未安装（%s 不可读）→ mnemo setup\n", path)
		return
	}
	// 比绝对路径：doctor 常常是 `./bin/mnemo doctor --db ./mnemo.db` 这样跑的，
	// 而钩子里写的是安装时的绝对路径 —— 拿相对路径去比会**永远不相等**，
	// 于是每次都报"不一致"（2026-11-28 撞到，与趋势基线那条是同一类假警报）。
	exeAbs, dbAbs := exe, dbPath
	if p, err := filepath.Abs(exe); err == nil {
		exeAbs = p
	}
	if p, err := filepath.Abs(dbPath); err == nil {
		dbAbs = p
	}
	want := claudeHookCommand(exeAbs, dbAbs)
	if strings.Contains(string(raw), want) {
		ok("Claude Code 注入钩子已安装（UserPromptSubmit）")
		return
	}
	if strings.Contains(string(raw), claudeHookMarker) {
		// 只报一句话，不进问题集：测试里跑的是临时二进制、用户也可能故意指另一个库 ——
		// 这属于"信息"不属于"坏了"（钩子本身在，注入就不会静默消失）。
		//
		// 文案必须指出**差在哪**：2026-11-28 注入预算从 800 调到 1200，钩子里的
		// `--budget 800` 没跟着变，而这里原话是"指向的二进制/库与当前不同"——
		// 人会去查路径，而路径是对的。差的是参数，不是路径。
		switch {
		case !strings.Contains(string(raw), exeAbs):
			fmt.Fprintf(out, "· Claude Code 钩子指向的二进制不是当前这个（%s）→ mnemo setup\n", exeAbs)
		case !strings.Contains(string(raw), dbAbs):
			fmt.Fprintf(out, "· Claude Code 钩子指向的库不是当前这个（%s）→ mnemo setup\n", dbAbs)
		default:
			fmt.Fprintf(out, "· Claude Code 钩子的参数与当前版本不同（二进制与库都对，例如注入预算）→ mnemo setup 可更新\n")
		}
		return
	}
	fmt.Fprintf(out, "· Claude Code 没装注入钩子（只有 MCP 主动查）→ mnemo setup\n")
}
