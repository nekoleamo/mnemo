package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestMergeMCPConfig MCP 配置合并的四种情形：新建 / 已有别家条目 / 幂等 / 坏 JSON 不动。
func TestMergeMCPConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := harnessConfig{Label: "t", Path: filepath.Join(dir, "mcp-adapter.json")}

	// 1) 文件不存在 → 新建
	res := mergeMCPConfig(cfg, "/usr/local/bin/mnemo", "/x/mnemo.db", false)
	if res.Err != nil || !res.Changed {
		t.Fatalf("应新建：%+v", res)
	}
	var got struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	raw, _ := os.ReadFile(cfg.Path)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("写出来的不是合法 JSON: %v\n%s", err, raw)
	}
	if s := got.MCPServers["mnemo"]; s.Command != "/usr/local/bin/mnemo" ||
		strings.Join(s.Args, " ") != "mcp --db /x/mnemo.db" {
		t.Fatalf("条目内容不对：%+v", s)
	}

	// 2) 再跑一次 → 幂等（不改、不写备份）
	before, _ := os.ReadFile(cfg.Path)
	res = mergeMCPConfig(cfg, "/usr/local/bin/mnemo", "/x/mnemo.db", false)
	if res.Err != nil || res.Changed {
		t.Fatalf("同样的配置不该重写：%+v", res)
	}
	if after, _ := os.ReadFile(cfg.Path); string(after) != string(before) {
		t.Fatal("幂等失败：文件内容变了")
	}

	// 3) 已有别家条目 + 库路径变了 → 只改 mnemo，别家不能丢
	if err := os.WriteFile(cfg.Path, []byte(`{"mcpServers":{"dbx":{"command":"dbx-mcp"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res = mergeMCPConfig(cfg, "/usr/local/bin/mnemo", "/y/mnemo.db", false)
	if res.Err != nil || !res.Changed {
		t.Fatalf("应更新：%+v", res)
	}
	if res.Backup == "" {
		t.Fatal("改文件前必须备份")
	}
	if _, err := os.Stat(res.Backup); err != nil {
		t.Fatalf("备份文件不在：%v", err)
	}
	raw, _ = os.ReadFile(cfg.Path)
	got = struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}{}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.MCPServers["dbx"]; !ok {
		t.Fatalf("别家条目被删了：%s", raw)
	}
	if strings.Join(got.MCPServers["mnemo"].Args, " ") != "mcp --db /y/mnemo.db" {
		t.Fatalf("mnemo 条目没更新：%s", raw)
	}

	// 4) 坏 JSON：一个字节都不动
	broken := []byte(`{"mcpServers": {`)
	if err := os.WriteFile(cfg.Path, broken, 0o644); err != nil {
		t.Fatal(err)
	}
	res = mergeMCPConfig(cfg, "/usr/local/bin/mnemo", "/z/mnemo.db", false)
	if res.Err == nil || res.Changed {
		t.Fatalf("坏 JSON 应该报错且不改：%+v", res)
	}
	if after, _ := os.ReadFile(cfg.Path); string(after) != string(broken) {
		t.Fatal("坏 JSON 文件被改动了")
	}
}

// TestSetupCommand 一条命令装好：登记源 → 首索引 → 写 MCP → 报告；重复跑幂等。
func TestSetupCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "1")

	sessDir := filepath.Join(home, ".pi", "agent", "sessions", "--tmp-proj--")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sess := filepath.Join(sessDir, "2026-09-01T00-00-00-000Z_01cli0000-aaaa-bbbb-cccc-dddddddddddd.jsonl")
	if err := os.WriteFile(sess, []byte(cliFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "db", "mnemo.db")

	out, err := runCLI(t, "setup", "--db", dbPath)
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if !strings.Contains(out, "登记采集源：pi") || !strings.Contains(out, "会话 1") {
		t.Fatalf("setup 输出不对：\n%s", out)
	}
	cfgPath := filepath.Join(home, ".pi", "agent", "mcp-adapter.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("MCP 配置没写：%v", err)
	}
	if !strings.Contains(string(raw), `"mnemo"`) || !strings.Contains(string(raw), dbPath) {
		t.Fatalf("MCP 配置内容不对：\n%s", raw)
	}

	// 第二次：源已登记、配置没变 → 不重复写
	out, err = runCLI(t, "setup", "--db", dbPath)
	if err != nil {
		t.Fatalf("setup2: %v\n%s", err, out)
	}
	if strings.Contains(out, "登记采集源：") {
		t.Fatalf("重复 setup 不该重复登记源：\n%s", out)
	}
	if !strings.Contains(out, "已有 mnemo 条目，未改") {
		t.Fatalf("重复 setup 不该重写 MCP 配置：\n%s", out)
	}
	// 已登记的源也不能丢
	if !strings.Contains(out, "会话 1") {
		t.Fatalf("第二次 setup 后会话数不该变：\n%s", out)
	}
}

// TestSetupNoMCP --no-mcp 时一个配置文件都不碰。
func TestSetupNoMCP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "1")
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "db", "mnemo.db")
	out, err := runCLI(t, "setup", "--db", dbPath, "--no-mcp")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "mcp-adapter.json")); !os.IsNotExist(err) {
		t.Fatalf("--no-mcp 不该写配置：%v", err)
	}
}

// TestSetupJSONStdoutClean --json 时 stdout 只能有一份可解析 JSON：
// 钩子/技能安装输出（installInjectHook/installClaudeHook/installSkill）以前直接传 out，
// 会打在 JSON 前面把 stdout 污染掉（2026-12-25 审查 high）。
func TestSetupJSONStdoutClean(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "1")
	// 环境变量覆盖的根目录指到不存在的路径（空串会回落默认 ~/.pi，隔离不了开发机）
	for _, k := range []string{"MNEMO_PI_ROOT", "MNEMO_CLAUDE_ROOT", "MNEMO_CODEX_ROOT", "CODEX_HOME"} {
		t.Setenv(k, filepath.Join(home, "no-such-"+k))
	}
	// 让三条安装分支都真的打印（pi + Claude Code 目录都在）
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "db", "mnemo.db")
	cmd := rootCmd()
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs([]string{"setup", "--db", dbPath, "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --json: %v\n%s", err, errBuf.String())
	}
	var rep setupReport
	if err := json.Unmarshal(outBuf.Bytes(), &rep); err != nil {
		t.Fatalf("stdout 不是纯 JSON（有 prose 混进来）：%v\n%s", err, outBuf.String())
	}
	// --json 下告警不能跟着 io.Discard 被吞：文档让 agent 用 warnings 字段判 setup 成败
	// 且每条告警只应出现一次（曾因直接 append + warnTee 捕获双重计入重复）
	if len(rep.Warnings) < 2 {
		t.Fatalf("--json 下 ⚠ 告警应进 warnings 字段（至少 2 条）：%+v", rep.Warnings)
	}
	seen := map[string]bool{}
	for _, w := range rep.Warnings {
		if w == "" || seen[w] {
			t.Fatalf("warnings 出现空串或重复条目：%v", rep.Warnings)
		}
		seen[w] = true
	}
	joined := strings.Join(rep.Warnings, " | ")
	if !strings.Contains(joined, "没探测到任何已知 harness") || !strings.Contains(joined, "还是没有会话") {
		t.Fatalf("warnings 应包含探测/会话两条告警：%s", joined)
	}
	// 探测告警自带的修复提示要保留在同一条里
	if !strings.Contains(joined, "可用 mnemo init") {
		t.Fatalf("告警应带可用 mnemo init 的提示：%s", joined)
	}
}

// TestSetupJSONWarningNoDuplicate 强制一条 MCP 失败分支：旧代码同时直接 append 与
// warnTee 捕获会产生两条文案不同的告警；现在只应有一条（且不带旧前缀格式）。
func TestSetupJSONWarningNoDuplicate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "1")
	for _, k := range []string{"MNEMO_PI_ROOT", "MNEMO_CLAUDE_ROOT", "MNEMO_CODEX_ROOT", "CODEX_HOME"} {
		t.Setenv(k, filepath.Join(home, "no-such-"+k))
	}
	// 让 pi 的 MCP 配置文件读不出来 → mergeMCPConfig 走 Err 分支
	adapter := filepath.Join(home, ".pi", "agent", "mcp-adapter.json")
	if err := os.MkdirAll(adapter, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "db", "mnemo.db")
	cmd := rootCmd()
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs([]string{"setup", "--db", dbPath, "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --json: %v\n%s", err, errBuf.String())
	}
	var rep setupReport
	if err := json.Unmarshal(outBuf.Bytes(), &rep); err != nil {
		t.Fatalf("stdout 不是纯 JSON：%v\n%s", err, outBuf.String())
	}
	nMCP := 0
	for _, w := range rep.Warnings {
		if strings.Contains(w, "MCP 配置") && strings.Contains(w, "未改") {
			nMCP++
		}
		// 旧代码手工 append 的格式（"<Label>: <err>" / "注入钩子: <err>" …）不能再出现
		for _, pre := range []string{"pi: ", "Claude Code: ", "注入钩子: ", "技能: "} {
			if strings.HasPrefix(w, pre) {
				t.Fatalf("出现旧的重复告警格式 %q：%v", pre, rep.Warnings)
			}
		}
	}
	if nMCP != 1 {
		t.Fatalf("MCP 失败告警应恰好 1 条，得到 %d 条：%v", nMCP, rep.Warnings)
	}
}

// TestSetupJSONPrefixedSourceNoFalseWarn 库里有已登记源时（即使关掉自动探测）不该误报
// 「没探测到任何已知 harness」，sources 里要如实列出已登记源。
func TestSetupJSONPrefixedSourceNoFalseWarn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "0")
	dbPath := filepath.Join(home, "db", "mnemo.db")
	sess := filepath.Join(home, "sessions")
	if err := os.MkdirAll(sess, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", sess); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	cmd := rootCmd()
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs([]string{"setup", "--db", dbPath, "--json", "--no-mcp", "--no-hook"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --json: %v\n%s", err, errBuf.String())
	}
	var rep setupReport
	if err := json.Unmarshal(outBuf.Bytes(), &rep); err != nil {
		t.Fatalf("stdout 不是纯 JSON：%v\n%s", err, outBuf.String())
	}
	if len(rep.Sources) == 0 || !strings.Contains(strings.Join(rep.Sources, ","), "（已登记）") {
		t.Fatalf("已登记源应列进 sources：%v", rep.Sources)
	}
	if strings.Contains(strings.Join(rep.Warnings, "|"), "没探测到任何已知 harness") {
		t.Fatalf("已有登记源时不该误报没探测到 harness：%v", rep.Warnings)
	}
}

// TestEmbedNoteWarningsContinuationBoundary 续行只并「比 ⚠ 行缩进更深」的行：
// 修复命令（4 空格）并入，同级缩进的「key 已设置」（2 空格）不能混进告警。
func TestEmbedNoteWarningsContinuationBoundary(t *testing.T) {
	note := "\nembedding：线上 http://x · m\n" +
		"  ⚠ 还没配（没有内置默认值）—— 不配就不会有向量路：\n" +
		"    mnemo model set embed_url http://127.0.0.1:18201\n" +
		"    mnemo model set embed_model foo\n" +
		"  key 已设置\n" +
		"提示：doctor something\n"
	ws := embedNoteWarnings(note)
	if len(ws) != 1 {
		t.Fatalf("应抽出 1 条告警：%v", ws)
	}
	if !strings.Contains(ws[0], "mnemo model set embed_url") || !strings.Contains(ws[0], "mnemo model set embed_model") {
		t.Fatalf("修复命令续行应并入告警：%q", ws[0])
	}
	if strings.Contains(ws[0], "key 已设置") || strings.Contains(ws[0], "doctor something") {
		t.Fatalf("同级/更浅缩进行不该混进告警：%q", ws[0])
	}
}

// TestSetupProEmbeddingFlags pro 档的 embedding 目标必须能由 setup 一条命令配完。
//
// 2026-11-28 修的两件事：
//  1. setup 的 Long 示例写着 --embed-url / --embed-model，但只有 init 有这两个 flag ——
//     照抄文档直接 `unknown flag`；
//  2. `setup --tier pro` 只写一行 meta 就结束，pro 档真正依赖的 embedding 目标一字不提
//     （默认指向本机 18201 + Qwen3-Embedding-0.6B，本机没这个服务就静默退化成 base）。
func TestSetupProEmbeddingFlags(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "0")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	dbPath := filepath.Join(home, "db", "mnemo.db")

	// 1) 显式配线上：flag 可用、写进 meta、输出里能看到
	out, err := runCLI(t, "setup", "--db", dbPath, "--no-mcp", "--no-hook",
		"--tier", "pro", "--embed-url", "https://api.example.com/v1", "--embed-model", "bge-m3")
	if err != nil {
		t.Fatalf("setup --embed-url 不该失败（曾报 unknown flag）：%v\n%s", err, out)
	}
	if !strings.Contains(out, "embedding：线上 https://api.example.com/v1 · bge-m3") {
		t.Fatalf("输出里应回显 embedding 目标：\n%s", out)
	}
	if !strings.Contains(out, "⚠ key **未设置**") {
		t.Fatalf("已配线上服务且缺 key 时要带 ⚠ 提示：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if v, err := db.MetaGet("embed_url"); err != nil {
		t.Fatalf("MetaGet(embed_url): %v", err)
	} else if v != "https://api.example.com/v1" {
		t.Fatalf("embed_url 没写进 meta：%q", v)
	}
	if v, err := db.MetaGet("embed_model"); err != nil {
		t.Fatalf("MetaGet(embed_model): %v", err)
	} else if v != "bge-m3" {
		t.Fatalf("embed_model 没写进 meta：%q", v)
	}
	if v, err := db.MetaGet("tier"); err != nil {
		t.Fatalf("MetaGet(tier): %v", err)
	} else if v != "pro" {
		t.Fatalf("tier 没写进 meta：%q", v)
	}

	// 2) 只切档、不配目标：必须把"默认指向谁"和"下一步"说出来，而不是静默
	home2 := t.TempDir()
	t.Setenv("HOME", home2)
	dbPath2 := filepath.Join(home2, "db", "mnemo.db")
	out, err = runCLI(t, "setup", "--db", dbPath2, "--no-mcp", "--no-hook", "--tier", "pro")
	if err != nil {
		t.Fatalf("setup --tier pro: %v\n%s", err, out)
	}
	if !strings.Contains(out, "还没配（没有内置默认值）") || !strings.Contains(out, "mnemo model set embed_url") {
		t.Fatalf("没配目标时要明说没有默认值并给出改法：\n%s", out)
	}
	if !strings.Contains(out, "mnemo vector build") {
		t.Fatalf("要给出建向量的下一步：\n%s", out)
	}
	if strings.Contains(out, "key **未设置**") {
		t.Fatalf("没配任何目标时不该误报线上 key 缺失：\n%s", out)
	}

	// 3) --json：key 未设置的告警也要进 warnings
	home3 := t.TempDir()
	t.Setenv("HOME", home3)
	t.Setenv("MNEMO_EMBED_KEY", "")
	cmd := rootCmd()
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs([]string{"setup", "--db", filepath.Join(home3, "db", "mnemo.db"), "--json",
		"--no-mcp", "--no-hook", "--tier", "pro",
		"--embed-url", "https://api.example.com/v1", "--embed-model", "bge-m3"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --json: %v\n%s", err, errBuf.String())
	}
	var rep setupReport
	if err := json.Unmarshal(outBuf.Bytes(), &rep); err != nil {
		t.Fatalf("stdout 不是纯 JSON：%v\n%s", err, outBuf.String())
	}
	joined := strings.Join(rep.Warnings, " | ")
	if !strings.Contains(joined, "key **未设置**") {
		t.Fatalf("--json warnings 应含 key 未设置告警：%s", joined)
	}

	// 4) --json + key 已设置：同级缩进的「key 已设置」不能混进任何 warning
	home4 := t.TempDir()
	t.Setenv("HOME", home4)
	t.Setenv("MNEMO_EMBED_KEY", "sk-test-set")
	cmd2 := rootCmd()
	var outBuf2, errBuf2 bytes.Buffer
	cmd2.SetOut(&outBuf2)
	cmd2.SetErr(&errBuf2)
	cmd2.SetArgs([]string{"setup", "--db", filepath.Join(home4, "db", "mnemo.db"), "--json",
		"--no-mcp", "--no-hook", "--tier", "pro",
		"--embed-url", "https://api.example.com/v1", "--embed-model", "bge-m3"})
	if err := cmd2.Execute(); err != nil {
		t.Fatalf("setup --json(key set): %v\n%s", err, errBuf2.String())
	}
	var rep2 setupReport
	if err := json.Unmarshal(outBuf2.Bytes(), &rep2); err != nil {
		t.Fatalf("stdout 不是纯 JSON：%v\n%s", err, outBuf2.String())
	}
	joined2 := strings.Join(rep2.Warnings, " | ")
	if strings.Contains(joined2, "key 已设置") || strings.Contains(joined2, "key **未设置**") {
		t.Fatalf("key 已设置时不该出现 key 相关告警：%s", joined2)
	}

	// 5) 自定义 --embed-key-env：key 从解析出的环境变量名读（不是写死 MNEMO_EMBED_KEY）
	home5 := t.TempDir()
	t.Setenv("HOME", home5)
	t.Setenv("MNEMO_EMBED_KEY", "")
	t.Setenv("MY_EMBED_KEY", "sk-custom")
	cmd3 := rootCmd()
	var outBuf3, errBuf3 bytes.Buffer
	cmd3.SetOut(&outBuf3)
	cmd3.SetErr(&errBuf3)
	cmd3.SetArgs([]string{"setup", "--db", filepath.Join(home5, "db", "mnemo.db"), "--json",
		"--no-mcp", "--no-hook", "--tier", "pro",
		"--embed-url", "https://api.example.com/v1", "--embed-model", "bge-m3",
		"--embed-key-env", "MY_EMBED_KEY"})
	if err := cmd3.Execute(); err != nil {
		t.Fatalf("setup --json(custom key env): %v\n%s", err, errBuf3.String())
	}
	var rep3 setupReport
	if err := json.Unmarshal(outBuf3.Bytes(), &rep3); err != nil {
		t.Fatalf("stdout 不是纯 JSON：%v\n%s", err, outBuf3.String())
	}
	if strings.Contains(strings.Join(rep3.Warnings, " | "), "key **未设置**") {
		t.Fatalf("自定义 --embed-key-env 已设 key 时不该报未设置：%v", rep3.Warnings)
	}

	// 6) 环境变量 MNEMO_EMBED_KEY_ENV 覆盖变量名（与 modelcfg 同源）
	home6 := t.TempDir()
	t.Setenv("HOME", home6)
	t.Setenv("MNEMO_EMBED_KEY", "")
	t.Setenv("MNEMO_EMBED_KEY_ENV", "MY_EMBED_KEY")
	t.Setenv("MY_EMBED_KEY", "sk-custom")
	cmd4 := rootCmd()
	var outBuf4, errBuf4 bytes.Buffer
	cmd4.SetOut(&outBuf4)
	cmd4.SetErr(&errBuf4)
	cmd4.SetArgs([]string{"setup", "--db", filepath.Join(home6, "db", "mnemo.db"), "--json",
		"--no-mcp", "--no-hook", "--tier", "pro",
		"--embed-url", "https://api.example.com/v1", "--embed-model", "bge-m3"})
	if err := cmd4.Execute(); err != nil {
		t.Fatalf("setup --json(env key env): %v\n%s", err, errBuf4.String())
	}
	var rep4 setupReport
	if err := json.Unmarshal(outBuf4.Bytes(), &rep4); err != nil {
		t.Fatalf("stdout 不是纯 JSON：%v\n%s", err, outBuf4.String())
	}
	if strings.Contains(strings.Join(rep4.Warnings, " | "), "key **未设置**") {
		t.Fatalf("MNEMO_EMBED_KEY_ENV 覆盖后已设 key 不该报未设置：%v", rep4.Warnings)
	}
	t.Setenv("MNEMO_EMBED_KEY_ENV", "")
}

// TestDoctorWarnsProEmbeddingUnreachable pro 档但服务连不通 = 召回静默退化，doctor 必须报。
func TestDoctorWarnsProEmbeddingUnreachable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "0")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	dbPath, _ := fixtureDB(t)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"tier": "pro", "embed_url": "http://127.0.0.1:1/v1", "embed_model": "m"} {
		if err := db.MetaSet(k, v); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err == nil {
		t.Fatalf("pro 档 embedding 不可用应让 doctor 非零退出：\n%s", out)
	}
	if !strings.Contains(out, "pro 档 embedding 不可用") {
		t.Fatalf("pro 档连不通 embedding 要报警：\n%s", out)
	}
}
