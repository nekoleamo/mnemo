package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Claude Code 的注入钩子（双钩子：UserPromptSubmit 每轮 + SessionStart(compact) 压缩后）。
//
// 为什么要有它：pi 的钩子是 extensions 目录里的一份 TS 副本，Claude Code 没有这个概念，
// 它只有 `settings.json` 里的 hooks（shell 命令 + stdin JSON）。早先那套系统退役时钩子被摘掉，
// 于是"不叫也会来"在 Claude Code 里直接消失了 —— 只剩模型主动调 MCP，实测大部分轮次不会调。
//
// 形状（Claude Code 的约定）：
//
//	{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"…"}]}]},
//	        "SessionStart":[{"matcher":"compact","hooks":[{"type":"command","command":"…"}]}]}}
//
// SessionStart 那条只给 matcher=compact（/compact 压缩后）：/resume、启动时不装 —— 那些时机
// 没有压缩后"上下文清零"的问题，装了只会把同一批记忆重复再送一遍。SessionStart 的 stdout
// 必须是 hookSpecificOutput.additionalContext JSON 信封（`inject --hook session_start` 已按它输出）。
//
// 命令把自己的 stdout 当上下文加进去，非 0 退出则丢弃 —— 所以 `mnemo inject` 天然适配
// （无命中输出 0 字节）。**不让用户装 jq**：读 JSON 取 prompt 由 mnemo 自己做（--stdin-json）。

// claudeHookMarker 钩子命令里认出「这是 mnemo inject」的子串形状（isClaudeHookCmd 只用它
// 定位参数段，前面还要求可执行文件基名是 mnemo）。
//
// 注意不要带前导空格（2026-11-27 踩过：marker 写成 " mnemo inject " 匹配不上，setup 每跑一次
// 就多写一条钩子）。
const claudeHookMarker = " inject --db "

// isClaudeHookCmd 用来识别「这条钩子是我们写的」（升级时按它去重，不碰用户自己的钩子）。
//
// 判据是可执行文件路径形态，不是裸子串：命令必须形如 `<exe> inject --db …`，且 `<exe>` 的
// 基名是 mnemo（含 shellArg 加的单引号与 .exe 后缀）。早先用裸子串 ` inject --db `：
// 用户自己的钩子命令里只要含这段字（如 `/opt/foo inject --db /tmp/x`）就会被当成
// mnemo 钩子去重/删掉（2027-01-01 债务：hook-marker）。
func isClaudeHookCmd(cmd string) bool {
	idx := strings.Index(cmd, claudeHookMarker)
	if idx <= 0 {
		return false
	}
	exe := strings.TrimSpace(cmd[:idx])
	if len(exe) >= 2 && exe[0] == '\'' && exe[len(exe)-1] == '\'' {
		exe = exe[1 : len(exe)-1]
	}
	base := filepath.Base(exe)
	return base == "mnemo" || base == "mnemo.exe"
}

// hasClaudeHookCmd 从 settings.json 原始字节里找有没有我们写的 mnemo 注入钩子
// （与 mergeClaudeHookGroup 同一判据 isClaudeHookCmd，不按裸子串扫）。
func hasClaudeHookCmd(raw []byte) bool {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return false
	}
	hooks, _ := root["hooks"].(map[string]any)
	for _, v := range hooks {
		groups, _ := v.([]any)
		for _, g := range groups {
			gm, ok := g.(map[string]any)
			if !ok {
				continue
			}
			list, _ := gm["hooks"].([]any)
			for _, h := range list {
				hm, ok := h.(map[string]any)
				if !ok {
					continue
				}
				if cmd, _ := hm["command"].(string); isClaudeHookCmd(cmd) {
					return true
				}
			}
		}
	}
	return false
}

// claudeSettingsPath Claude Code 的用户级设置（hooks 在这里）。
func claudeSettingsPath(home string) string {
	return filepath.Join(home, ".claude", "settings.json")
}

// claudeAbsPaths 把 exe / dbPath 转成绝对路径。
//
// 三个路径都必须绝对：钩子是在 harness 的 cwd 里跑的（跟 MCP 那条幽灵库同一个坑）。
func claudeAbsPaths(exe, dbPath string) (string, string) {
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	return exe, dbPath
}

// shellArg 把一个参数安全地拼进 POSIX shell 命令：安全字符原样，否则单引号包裹
// （内部 `'` 转义为 `'\”`）。路径里的空格/引号/`$`/反引号不会注入或截断钩子命令。
// 安全路径不加引号，保持旧命令形状与 doctor 的字符串比较口径不变。
func shellArg(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		safe := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("_./:@%+=,-", r)
		if !safe {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

// claudeHookCommand 要写进 settings.json 的 UserPromptSubmit 命令（每轮注入）。
func claudeHookCommand(exe, dbPath string) string {
	exe, dbPath = claudeAbsPaths(exe, dbPath)
	// --hook per_turn：这条钩子挂在 UserPromptSubmit 上，每轮都触发（不是会话开头那一次）。
	// 不传它，inject_log.hook 就恒为 session_start，“两种时机的采纳率”永远分不开。
	return fmt.Sprintf("%s inject --db %s --budget %d --hook per_turn --stdin-json prompt",
		shellArg(exe), shellArg(dbPath), DefaultInjectBudget)
}

// claudeCompactHookCommand 要写进 settings.json 的 SessionStart(matcher=compact) 命令。
//
// 与 per_turn 的差别只在 --hook：session_start 时 `inject` 的 stdout 会包成
// hookSpecificOutput.additionalContext JSON 信封（纯文本会被 SessionStart 钩子丢掉）。
func claudeCompactHookCommand(exe, dbPath string) string {
	exe, dbPath = claudeAbsPaths(exe, dbPath)
	return fmt.Sprintf("%s inject --db %s --budget %d --hook session_start --stdin-json prompt",
		shellArg(exe), shellArg(dbPath), DefaultInjectBudget)
}

// claudeHookSpec 一条要合并进 settings.json 的钩子（事件名 + matcher（可空）+ 命令）。
type claudeHookSpec struct {
	Event   string
	Matcher string
	Command string
}

// claudeHookSpecs 两条钩子：每轮（UserPromptSubmit）+ 压缩后（SessionStart，matcher 仅 compact）。
func claudeHookSpecs(exe, dbPath string) []claudeHookSpec {
	return []claudeHookSpec{
		{Event: "UserPromptSubmit", Command: claudeHookCommand(exe, dbPath)},
		{Event: "SessionStart", Matcher: "compact", Command: claudeCompactHookCommand(exe, dbPath)},
	}
}

// mergeClaudeHookGroup 把一条钩子合并进某个事件分组（幂等）：
// 已有同命令的钩子 → 沿用；旧路径/重复的 mnemo 钩子（marker 命中）→ 丢弃；用户自己的钩子原样留。
// 返回是否有改动。
func mergeClaudeHookGroup(hooks map[string]any, sp claudeHookSpec) bool {
	groups, _ := hooks[sp.Event].([]any)
	want := map[string]any{"type": "command", "command": sp.Command}
	found, dropped, patched := false, false, false
	out := make([]any, 0, len(groups)+1)
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			out = append(out, g)
			continue
		}
		list, _ := gm["hooks"].([]any)
		keep := make([]any, 0, len(list))
		ours := false
		for _, h := range list {
			hm, ok := h.(map[string]any)
			cmd, _ := hm["command"].(string)
			if !ok || !isClaudeHookCmd(cmd) {
				keep = append(keep, h) // 用户自己的钩子：原样留着
				continue
			}
			// 是我们的钩子：第一条命令一致的沿用，其余（重复/旧路径/旧 hook 名）丢掉
			if cmd == sp.Command && !found {
				found = true
				ours = true
				keep = append(keep, h)
				continue
			}
			dropped = true
		}
		// 同一条命令挂在哪个 matcher 下也得对：SessionStart 必须 matcher=compact。
		if ours && sp.Matcher != "" {
			if cur, _ := gm["matcher"].(string); cur != sp.Matcher {
				gm["matcher"] = sp.Matcher
				patched = true
			}
		}
		if len(keep) > 0 {
			gm["hooks"] = keep
			out = append(out, gm)
		}
	}
	if found && !dropped && !patched {
		return false // 已就位且没有多余条目：一个字节都不改
	}
	if !found {
		g := map[string]any{"hooks": []any{want}}
		if sp.Matcher != "" {
			g["matcher"] = sp.Matcher
		}
		out = append(out, g)
	}
	hooks[sp.Event] = out
	return true
}

// mergeClaudeHook 把注入钩子合并进 settings.json（幂等；双钩子都合）。
//
// 四条规矩与 MCP 那条一致：
//   - 文件解析不了 → 一个字节都不动，把错误报出来；
//   - 已经有指向同一命令的钩子 → 不改（重复 setup 不产生 diff）；
//   - 有旧版 mnemo 钩子（命令变了，如二进制路径变了）→ 替换，不留两条；
//   - 改之前备份 .mnemo.bak。
func mergeClaudeHook(path string, specs ...claudeHookSpec) (changed bool, backup string, err error) {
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
	changedAny := false
	for _, sp := range specs {
		if mergeClaudeHookGroup(hooks, sp) {
			changedAny = true
		}
	}
	if !changedAny {
		return false, "", nil
	}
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
	specs := claudeHookSpecs(exe, dbPath)
	if dry {
		fmt.Fprintf(out, "（dry）会向 %s 写入 Claude Code 注入钩子：UserPromptSubmit → %s；SessionStart(matcher=compact) → %s\n",
			path, specs[0].Command, specs[1].Command)
		return nil
	}
	changed, backup, err := mergeClaudeHook(path, specs...)
	if err != nil {
		return err
	}
	switch {
	case changed && backup != "":
		fmt.Fprintf(out, "注入钩子（Claude Code）：已写入 %s（UserPromptSubmit 每轮 + SessionStart(matcher=compact) 压缩后；备份 %s）\n", path, backup)
	case changed:
		fmt.Fprintf(out, "注入钩子（Claude Code）：已写入 %s（UserPromptSubmit 每轮 + SessionStart(matcher=compact) 压缩后）\n", path)
	default:
		fmt.Fprintf(out, "注入钩子（Claude Code）：已是最新（%s）\n", path)
	}
	return nil
}

// checkClaudeHook doctor 用：装了 Claude Code 但没钩子时提示一句。
//
// 两条钩子（UserPromptSubmit 每轮 + SessionStart matcher=compact 压缩后）分开看：
// 只装了 per_turn（旧版 setup 装的）时要说清缺的是哪一条 —— 否则一句"已安装"会把
// 压缩后重注入的缺口盖住。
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
	exeAbs, dbAbs := claudeAbsPaths(exe, dbPath)
	perTurn, compact := claudeHookCommand(exeAbs, dbAbs), claudeCompactHookCommand(exeAbs, dbAbs)
	hasPerTurn := strings.Contains(string(raw), perTurn)
	hasCompact := strings.Contains(string(raw), compact)
	switch {
	case hasPerTurn && hasCompact:
		ok("Claude Code 注入钩子已安装（UserPromptSubmit 每轮 + SessionStart(compact) 压缩后）")
		return
	case hasPerTurn:
		fmt.Fprintf(out, "· Claude Code 缺压缩后重注入钩子（SessionStart matcher=compact）→ mnemo setup 可补装\n")
		return
	case hasCompact:
		fmt.Fprintf(out, "· Claude Code 缺每轮注入钩子（UserPromptSubmit）→ mnemo setup 可补装\n")
		return
	}
	if hasClaudeHookCmd(raw) {
		// 只报一句话，不进问题集：测试里跑的是临时二进制、用户也可能故意指另一个库 ——
		// 这属于"信息"不属于"坏了"（钩子本身在，注入就不会静默消失）。
		//
		// 文案必须指出**差在哪**：2026-11-28 注入预算从 800 调到 1200，钩子里的
		// `--budget 800` 没跟着变，而这里原话是"指向的二进制/库与当前不同"——
		// 人会去查路径，而路径是对的。差的是参数，不是路径。
		switch {
		case !strings.Contains(string(raw), shellArg(exeAbs)):
			fmt.Fprintf(out, "· Claude Code 钩子指向的二进制不是当前这个（%s）→ mnemo setup\n", exeAbs)
		case !strings.Contains(string(raw), shellArg(dbAbs)):
			fmt.Fprintf(out, "· Claude Code 钩子指向的库不是当前这个（%s）→ mnemo setup\n", dbAbs)
		default:
			fmt.Fprintf(out, "· Claude Code 钩子的参数与当前版本不同（二进制与库都对，例如注入预算）→ mnemo setup 可更新\n")
		}
		return
	}
	fmt.Fprintf(out, "· Claude Code 没装注入钩子（只有 MCP 主动查）→ mnemo setup\n")
}
