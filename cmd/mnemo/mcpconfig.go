// MCP 配置的「写配置」部分：只登记**实测过**的格式 + 路径 + 键路径。
//
// 为什么这么保守：写坏用户的全局配置文件比不写更糟（一次坏的 json/toml 会让 harness 直接起不来），
// 所以这里不做模糊匹配、不自动发现配置文件、不猜格式。
//
// 新增一条 = 在 registry() 里加一行 + 一个 round-trip 测试（cmd/mnemo/mcpconfig_test.go）。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// Format 配置文件格式。只支持实测过的两种：JSON（pi / Claude Code / Gemini CLI）与
// TOML（Codex CLI 的 config.toml）。
type Format string

const (
	FormatJSON Format = "json"
	FormatTOML Format = "toml"
)

// harnessConfig harness 的 MCP 配置文件位置与写法。
type harnessConfig struct {
	Label  string
	Path   string
	Format Format
	// Keys JSON：容器键路径（如 ["mcpServers"]）；TOML：表路径（如 ["mcp_servers"]）。
	Keys []string
}

// registry 本机已安装 harness 的 MCP 配置文件（按存在性过滤）。
//
// 每条都对应一次实测：
//   - pi        ~/.pi/agent/mcp-adapter.json   {"mcpServers": {...}}           （pi 文档 + 本机实测）
//   - Claude Code ~/.claude.json               {"mcpServers": {...}}           （官方用户级配置）
//   - Gemini CLI ~/.gemini/settings.json       {"mcpServers": {...}}           （geminicli.com/docs/tools/mcp-server）
//   - Codex CLI  $CODEX_HOME/config.toml       [mcp_servers.<名>]              （openai/codex 的 mcp_edit.rs）
func registry() []harnessConfig {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var out []harnessConfig
	if dirExists(filepath.Join(home, ".pi", "agent")) {
		out = append(out, harnessConfig{
			Label: "pi", Format: FormatJSON, Keys: []string{"mcpServers"},
			Path: filepath.Join(home, ".pi", "agent", "mcp-adapter.json"),
		})
	}
	if dirExists(filepath.Join(home, ".claude")) {
		out = append(out, harnessConfig{
			Label: "Claude Code", Format: FormatJSON, Keys: []string{"mcpServers"},
			Path: filepath.Join(home, ".claude.json"),
		})
	}
	if dirExists(filepath.Join(home, ".gemini")) {
		out = append(out, harnessConfig{
			Label: "Gemini CLI", Format: FormatJSON, Keys: []string{"mcpServers"},
			Path: filepath.Join(home, ".gemini", "settings.json"),
		})
	}
	codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	if dirExists(codexHome) {
		out = append(out, harnessConfig{
			Label: "Codex CLI", Format: FormatTOML, Keys: []string{"mcp_servers"},
			Path: filepath.Join(codexHome, "config.toml"),
		})
	}
	return out
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// mcpMergeResult 合并结果（setup 打印与测试都用它）。
type mcpMergeResult struct {
	Changed bool
	Backup  string
	Err     error
	Note    string // 没改但值得说一句（例如「已有条目，未改」）
}

// mcpEntry 要写入的条目（stdio 服务器；pi / Claude / Gemini / Codex 的字段名一致）。
func mcpEntry(exe, dbPath, harness string) map[string]any {
	// 库路径必须是**绝对**的：harness 在它自己的 cwd 里 spawn mnemo，
	// 写相对的 `./mnemo.db` 等于让每个 agent 各建一个空库 —— 静默 0 命中的幽灵库
	// 已经咬过两次（2026-11 / 2026-11-27）。Abs 失败就原样写（不隐瘨错误）。
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	entry := map[string]any{
		"command": exe,
		"args":    []string{"mcp", "--db", dbPath},
	}
	// 显式给 HOME/PATH：避免 harness 以 inheritEnv=false 起进程时连 $HOME 都没有
	// （mnemo 要靠它找默认库/域包）。
	env := map[string]any{}
	for _, k := range []string{"HOME", "PATH"} {
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	// 来源会话：MCP 的 `mode=remember` 写回必须带 source_session（点不回会话的记忆等于凭空出现）。
	// 只有 pi 在 MCP env 里支持 ${VAR} 展开（见 pi docs/mcp.md §"env 可用环境变量"），
	// 别的 harness 不写这一条 —— 写个不展开的字面量反而会把 `${PI_SESSION_ID}` 当会话 id 存进库。
	if harness == "pi" {
		env["MNEMO_SESSION"] = "${PI_SESSION_ID}"
	}
	if len(env) > 0 {
		entry["env"] = env
		entry["inheritEnv"] = false
	}
	return entry
}

// mergeMCPConfig 幂等地把 mnemo 条目写进 harness 的 MCP 配置。
//
// 四条约束，每条都对应一种"帮用户配置反而把用户惹毛"：
//   - 文件解析不了 → 一个字节都不动，把错误报出来（不猜用户的格式）；
//   - 已经有 mnemo 条目且指向同一个库 → 不改（重复 setup 不该产生 git diff）；
//   - 改之前复制一份 .mnemo.bak（可回滚）；
//   - 写临时文件再 rename（中途失败不会留下半截文件）。
func mergeMCPConfig(cfg harnessConfig, exe, dbPath string, dry bool) mcpMergeResult {
	if cfg.Format == "" {
		cfg.Format = FormatJSON
	}
	if len(cfg.Keys) == 0 {
		cfg.Keys = []string{"mcpServers"}
	}
	if cfg.Format == FormatTOML {
		return mergeTOML(cfg, exe, dbPath, dry)
	}
	return mergeJSON(cfg, exe, dbPath, dry)
}

func mergeJSON(cfg harnessConfig, exe, dbPath string, dry bool) mcpMergeResult {
	root := map[string]any{}
	raw, err := os.ReadFile(cfg.Path)
	switch {
	case err == nil:
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &root); err != nil {
				return mcpMergeResult{Err: fmt.Errorf("不是合法 JSON（%v），未改动", err)}
			}
		}
	case os.IsNotExist(err):
		// 允许新建（父目录存在才会走到这里）
	default:
		return mcpMergeResult{Err: err}
	}

	servers := jsonSub(root, cfg.Keys)
	want := mcpEntry(exe, dbPath, cfg.Label)
	if cur, ok := servers["mnemo"].(map[string]any); ok && sameMCPServer(cur, want) {
		return mcpMergeResult{Note: "已有 mnemo 条目，未改"} // 已经是对的
	}
	if dry {
		return mcpMergeResult{Changed: true}
	}
	servers["mnemo"] = want

	buf, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return mcpMergeResult{Err: err}
	}
	return writeAtomic(cfg.Path, append(buf, '\n'), raw)
}

// jsonSub 取（必要时创建）容器键路径，如 root["mcpServers"]。
func jsonSub(root map[string]any, keys []string) map[string]any {
	cur := root
	for _, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[k] = next
		}
		cur = next
	}
	return cur
}

// mergeTOML 只做「表不存在就追加」，绝不重排/重写整个文件。
//
// 为什么不用 encode 回写：BurntSushi 的编码会丢掉用户的注释与键顺序，而 config.toml 是
// 用户自己的全局配置（注释里常有 token 说明）。追加一段文本 + 解析校验，风险最小。
func mergeTOML(cfg harnessConfig, exe, dbPath string, dry bool) mcpMergeResult {
	raw, err := os.ReadFile(cfg.Path)
	if err != nil && !os.IsNotExist(err) {
		return mcpMergeResult{Err: err}
	}
	var parsed map[string]any
	if len(raw) > 0 {
		if _, err := toml.Decode(string(raw), &parsed); err != nil {
			return mcpMergeResult{Err: fmt.Errorf("不是合法 TOML（%v），未改动", err)}
		}
	}
	tablePath := strings.Join(cfg.Keys, ".")
	servers := tableAt(parsed, cfg.Keys)
	stale := false
	if cur, ok := servers["mnemo"].(map[string]any); ok {
		want := mcpEntry(exe, dbPath, cfg.Label)
		if sameMCPServer(cur, want) {
			return mcpMergeResult{Note: "已有 mnemo 条目，未改"}
		}
		stale = true
	}
	if dry {
		return mcpMergeResult{Changed: true}
	}

	block := renderTOMLBlock(tablePath, exe, dbPath)
	body := string(raw)
	if stale {
		// 指向旧二进制/旧库 → 先摘掉旧的两张表再重写。
		// 2026-12-06 之前这里只报一句「已存在但指向别的库/命令，未改动（请手动改）」，
		// 于是 MCP 一直指着 v0.4.4，而 setup 每次都报成功。
		body = stripTOMLTables(body, tablePath+".mnemo")
	}
	if len(body) > 0 && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	if len(body) > 0 {
		body += "\n"
	}
	body += block

	// 写之前再解析一遍：追加后必须仍是合法 TOML，且 mnemo 表真的出现了
	var check map[string]any
	if _, err := toml.Decode(body, &check); err != nil {
		return mcpMergeResult{Err: fmt.Errorf("追加后不是合法 TOML（%v），未改动", err)}
	}
	if _, ok := tableAt(check, cfg.Keys)["mnemo"].(map[string]any); !ok {
		return mcpMergeResult{Err: fmt.Errorf("追加后没找到 [%s.mnemo]，未改动", tablePath)}
	}
	return writeAtomic(cfg.Path, []byte(body), raw)
}

// stripTOMLTables 删掉 `[prefix]` 与 `[prefix.xxx]` 这些表（含其下的键行）。
//
// 只按表头切段、不碰其它表：Codex 的 config.toml 是用户自己的全局配置（注释里常有 token 说明），
// 整体重写会丢掉这些。调用方写完还会重新解析一次，解析不过就不落盘。
func stripTOMLTables(body, prefix string) string {
	var out []string
	dropping := false
	for _, line := range strings.Split(body, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "[") {
			dropping = t == "["+prefix+"]" || strings.HasPrefix(t, "["+prefix+".")
		}
		if !dropping {
			out = append(out, line)
		}
	}
	return strings.TrimLeft(strings.Join(out, "\n"), "\n")
}

// mcpCommand 各 harness 配置里 mnemo 条目当前指向的命令（doctor 对照入口用，只读）。
type mcpCommand struct {
	Label string
	Path  string
	Bin   string
}

// mcpCommands 读出已装配置里的 mnemo command。
//
// 为什么要这条对照（2026-12-06）：MCP 那条 command 指着 v0.4.4，而钩子指向另一个路径，
// 两边各说各话，而 doctor 只能看到「本进程」这一格 —— 这种偏差永远不会被报出来。
func mcpCommands() []mcpCommand {
	var out []mcpCommand
	for _, cfg := range registry() {
		raw, err := os.ReadFile(cfg.Path)
		if err != nil || len(raw) == 0 {
			continue
		}
		var root map[string]any
		if cfg.Format == FormatTOML {
			if _, err := toml.Decode(string(raw), &root); err != nil {
				continue
			}
		} else if err := json.Unmarshal(raw, &root); err != nil {
			continue
		}
		e, ok := tableAt(root, cfg.Keys)["mnemo"].(map[string]any)
		if !ok {
			continue
		}
		if bin, _ := e["command"].(string); bin != "" {
			out = append(out, mcpCommand{Label: cfg.Label, Path: cfg.Path, Bin: bin})
		}
	}
	return out
}

// tableAt 取 TOML 里的表路径（不存在返回空 map）。
func tableAt(root map[string]any, keys []string) map[string]any {
	cur := root
	for _, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return map[string]any{}
		}
		cur = next
	}
	return cur
}

// renderTOMLBlock Codex 的 stdio 写法：[mcp_servers.mnemo] + [mcp_servers.mnemo.env]。
func renderTOMLBlock(tablePath, exe, dbPath string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s.mnemo]\n", tablePath)
	fmt.Fprintf(&b, "command = %s\n", tomlString(exe))
	fmt.Fprintf(&b, "args = [%s, %s, %s]\n", tomlString("mcp"), tomlString("--db"), tomlString(dbPath))
	var envKeys []string
	for _, k := range []string{"HOME", "PATH"} {
		if os.Getenv(k) != "" {
			envKeys = append(envKeys, k)
		}
	}
	if len(envKeys) > 0 {
		fmt.Fprintf(&b, "\n[%s.mnemo.env]\n", tablePath)
		for _, k := range envKeys {
			fmt.Fprintf(&b, "%s = %s\n", k, tomlString(os.Getenv(k)))
		}
	}
	return b.String()
}

func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// writeAtomic 备份 + 临时文件 + rename（中途失败不会留下半截配置）。
func writeAtomic(path string, buf, raw []byte) mcpMergeResult {
	backup := ""
	if len(raw) > 0 {
		backup = path + ".mnemo.bak"
		if err := os.WriteFile(backup, raw, 0o644); err != nil {
			return mcpMergeResult{Err: fmt.Errorf("备份失败（%v），未改动", err)}
		}
	}
	tmp := path + ".mnemo.tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return mcpMergeResult{Err: err}
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return mcpMergeResult{Err: err}
	}
	return mcpMergeResult{Changed: true, Backup: backup}
}

// sameMCPServer 既有条目是否与目标等价（只比 command / args，env 差异不重写）。
func sameMCPServer(cur, want map[string]any) bool {
	if c, _ := cur["command"].(string); c != want["command"] {
		return false
	}
	wantArgs, _ := want["args"].([]string)
	switch got := cur["args"].(type) {
	case []any:
		if len(got) != len(wantArgs) {
			return false
		}
		for i := range wantArgs {
			if s, _ := got[i].(string); s != wantArgs[i] {
				return false
			}
		}
	case []string:
		if len(got) != len(wantArgs) {
			return false
		}
		for i := range wantArgs {
			if got[i] != wantArgs[i] {
				return false
			}
		}
	default:
		return false
	}
	// env 也必须比：只比 command/args 时，**新增的环境变量永远不会被写进已有安装**
	// （2026-11-28 加 MNEMO_SESSION=${PI_SESSION_ID} 就是踩在这里：setup 报"已有条目，未改"，
	// 而 remember 因为没有来源会话一直拒写，看着像功能坏了）。
	wantEnv, _ := want["env"].(map[string]any)
	curEnv, _ := cur["env"].(map[string]any)
	if len(wantEnv) != len(curEnv) {
		return false
	}
	for k, v := range wantEnv {
		wantVal, _ := v.(string)
		curVal, _ := curEnv[k].(string)
		if curVal != wantVal {
			return false
		}
	}
	// inheritEnv 同理：它是"要不要继承 harness 的环境"的开关，改了必须重写
	wantInherit, _ := want["inheritEnv"].(bool)
	curInherit, _ := cur["inheritEnv"].(bool)
	return wantInherit == curInherit
}
