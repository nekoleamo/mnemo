package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// TestMCPFormatsRoundTrip F8 的验收：每种登记格式都在 tmp 里做一次
// 「fixture → 合并 → 重新解析 → 原有键一个不少 + mnemo 条目正确」，坏文件一字不动。
func TestMCPFormatsRoundTrip(t *testing.T) {
	exe, dbPath := "/usr/local/bin/mnemo", "/x/mnemo.db"

	t.Run("json/gemini", func(t *testing.T) {
		dir := t.TempDir()
		cfg := harnessConfig{Label: "Gemini CLI", Format: FormatJSON, Keys: []string{"mcpServers"},
			Path: filepath.Join(dir, "settings.json")}
		// 真实形状的现有配置：有主题、有别的 MCP server、有 comment 之外的其它键
		orig := `{
  "theme": "GitHub",
  "mcpServers": {
    "dbx": {
      "command": "dbx-mcp",
      "args": ["--stdio"]
    }
  }
}`
		if err := os.WriteFile(cfg.Path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		res := mergeMCPConfig(cfg, exe, dbPath, false)
		if res.Err != nil || !res.Changed {
			t.Fatalf("应该写入：%+v", res)
		}
		var got map[string]any
		raw, _ := os.ReadFile(cfg.Path)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("写出来的不是合法 JSON：%v", err)
		}
		if got["theme"] != "GitHub" {
			t.Fatalf("原有键丢了：%v", got)
		}
		servers, _ := got["mcpServers"].(map[string]any)
		if _, ok := servers["dbx"]; !ok {
			t.Fatalf("别家的条目丢了：%v", servers)
		}
		entry, _ := servers["mnemo"].(map[string]any)
		if entry["command"] != exe {
			t.Fatalf("mnemo 条目不对：%v", entry)
		}
		// 幂等：第二次一个字节都不动
		before := string(raw)
		if res := mergeMCPConfig(cfg, exe, dbPath, false); res.Changed || res.Err != nil {
			t.Fatalf("重复写入应幂等：%+v", res)
		}
		if after, _ := os.ReadFile(cfg.Path); string(after) != before {
			t.Fatal("幂等失败：文件被重写")
		}
	})

	t.Run("json/坏文件不动", func(t *testing.T) {
		dir := t.TempDir()
		cfg := harnessConfig{Label: "Gemini CLI", Format: FormatJSON, Keys: []string{"mcpServers"},
			Path: filepath.Join(dir, "settings.json")}
		bad := `{"mcpServers": {oops`
		if err := os.WriteFile(cfg.Path, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		res := mergeMCPConfig(cfg, exe, dbPath, false)
		if res.Err == nil {
			t.Fatal("坏 JSON 必须报错")
		}
		if after, _ := os.ReadFile(cfg.Path); string(after) != bad {
			t.Fatal("坏文件被改了")
		}
	})

	t.Run("toml/codex", func(t *testing.T) {
		dir := t.TempDir()
		cfg := harnessConfig{Label: "Codex CLI", Format: FormatTOML, Keys: []string{"mcp_servers"},
			Path: filepath.Join(dir, "config.toml")}
		// 真实 config.toml 的样子：注释 + 顶层键 + 另一张子表 + 另一台 MCP server
		orig := `# 我的 codex 配置
model = "gpt-5"
approval_policy = "on-request"

[mcp_servers.dbx]
command = "dbx-mcp"
args = ["--stdio"]

[projects."/Users/x/proj"]
trust_level = "trusted"
`
		if err := os.WriteFile(cfg.Path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		res := mergeMCPConfig(cfg, exe, dbPath, false)
		if res.Err != nil || !res.Changed {
			t.Fatalf("应该追加：%+v", res)
		}
		raw, _ := os.ReadFile(cfg.Path)
		body := string(raw)
		// 注释与顺序一字不动（追加式写入；重编码会丢掉注释）
		if !strings.HasPrefix(body, "# 我的 codex 配置\n") {
			t.Fatalf("注释被吃掉了：\n%s", body)
		}
		if !strings.Contains(body, "trust_level = \"trusted\"") {
			t.Fatalf("原有内容丢了：\n%s", body)
		}
		var got map[string]any
		if _, err := toml.Decode(body, &got); err != nil {
			t.Fatalf("写出来的不是合法 TOML：%v\n%s", err, body)
		}
		if got["model"] != "gpt-5" {
			t.Fatalf("顶层键丢了：%v", got)
		}
		servers, _ := got["mcp_servers"].(map[string]any)
		if _, ok := servers["dbx"]; !ok {
			t.Fatalf("别家的条目丢了：%v", servers)
		}
		entry, ok := servers["mnemo"].(map[string]any)
		if !ok {
			t.Fatalf("没写进 mnemo：%v", servers)
		}
		if entry["command"] != exe {
			t.Fatalf("command 不对：%v", entry)
		}
		args, _ := entry["args"].([]any)
		if len(args) != 3 || args[0] != "mcp" || args[1] != "--db" || args[2] != dbPath {
			t.Fatalf("args 不对：%v", entry["args"])
		}
		if runtime.GOOS != "windows" { // windows 上 HOME/PATH 也在，但键名大小写敏感，单独看没意义
			if env, _ := entry["env"].(map[string]any); env == nil || env["HOME"] == nil {
				t.Fatalf("env 表没写对：%v", entry)
			}
		}
		// 幂等
		before := body
		if res := mergeMCPConfig(cfg, exe, dbPath, false); res.Changed || res.Err != nil {
			t.Fatalf("重复写入应幂等：%+v", res)
		}
		if after, _ := os.ReadFile(cfg.Path); string(after) != before {
			t.Fatal("幂等失败：文件被重写")
		}
	})

	// Codex 那边以前只报"已存在但指向别的库，未改动（请手动改）" —— 于是 MCP 一直指着
	// v0.4.4，而 setup 每次都报成功（2026-12-06）。现在覆盖掉那两张表，其它表与注释保留。
	t.Run("toml/已存在但指向别的库则覆盖", func(t *testing.T) {
		dir := t.TempDir()
		cfg := harnessConfig{Label: "Codex CLI", Format: FormatTOML, Keys: []string{"mcp_servers"},
			Path: filepath.Join(dir, "config.toml")}
		orig := "model = \"gpt-5\"\n\n[mcp_servers.mnemo]\ncommand = \"/old/mnemo\"\nargs = [\"mcp\", \"--db\", \"/old.db\"]\n\n[mcp_servers.dbx]\ncommand = \"/usr/bin/dbx\"\n"
		if err := os.WriteFile(cfg.Path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		res := mergeMCPConfig(cfg, exe, dbPath, false)
		if res.Err != nil || !res.Changed {
			t.Fatalf("旧条目应被覆盖：%+v", res)
		}
		after, _ := os.ReadFile(cfg.Path)
		got := string(after)
		if strings.Contains(got, "/old/mnemo") || strings.Contains(got, "/old.db") {
			t.Fatalf("旧 command/库还在：\n%s", got)
		}
		if !strings.Contains(got, exe) || !strings.Contains(got, dbPath) {
			t.Fatalf("没写进新的 command/库：\n%s", got)
		}
		if !strings.Contains(got, "model = \"gpt-5\"") || !strings.Contains(got, "[mcp_servers.dbx]") {
			t.Fatalf("不该动别的表/键：\n%s", got)
		}
		// 覆盖之后必须幂等（连续两次 setup 不该每次都说"改了"）
		if res := mergeMCPConfig(cfg, exe, dbPath, false); res.Changed || res.Err != nil {
			t.Fatalf("覆盖后应幂等：%+v", res)
		}
	})

	t.Run("toml/坏文件不动", func(t *testing.T) {
		dir := t.TempDir()
		cfg := harnessConfig{Label: "Codex CLI", Format: FormatTOML, Keys: []string{"mcp_servers"},
			Path: filepath.Join(dir, "config.toml")}
		bad := "model = \"gpt-5\"\n[mcp_servers\n"
		if err := os.WriteFile(cfg.Path, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if res := mergeMCPConfig(cfg, exe, dbPath, false); res.Err == nil {
			t.Fatal("坏 TOML 必须报错")
		}
		if after, _ := os.ReadFile(cfg.Path); string(after) != bad {
			t.Fatal("坏文件被改了")
		}
	})

	t.Run("toml/新建文件", func(t *testing.T) {
		dir := t.TempDir()
		cfg := harnessConfig{Label: "Codex CLI", Format: FormatTOML, Keys: []string{"mcp_servers"},
			Path: filepath.Join(dir, "config.toml")}
		if res := mergeMCPConfig(cfg, exe, dbPath, false); res.Err != nil || !res.Changed {
			t.Fatalf("空目录应能新建：%+v", res)
		}
		raw, _ := os.ReadFile(cfg.Path)
		var got map[string]any
		if _, err := toml.Decode(string(raw), &got); err != nil {
			t.Fatalf("新建的 TOML 不合法：%v\n%s", err, raw)
		}
	})
}

// TestMCPRegistryPaths 登记表本身：路径与格式都是「实测过的那几条」，不多不少。
func TestMCPRegistryPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	for _, d := range []string{".pi/agent", ".claude", ".gemini", ".codex"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := registry()
	want := map[string]Format{
		".pi/agent/mcp-adapter.json": FormatJSON,
		".claude.json":               FormatJSON,
		".gemini/settings.json":      FormatJSON,
		".codex/config.toml":         FormatTOML,
	}
	if len(got) != len(want) {
		t.Fatalf("登记了 %d 条，期望 %d：%+v", len(got), len(want), got)
	}
	for _, c := range got {
		rel, err := filepath.Rel(home, c.Path)
		if err != nil {
			t.Fatal(err)
		}
		f, ok := want[rel]
		if !ok {
			t.Fatalf("多了没实测过的路径：%s", rel)
		}
		if c.Format != f {
			t.Fatalf("%s 的格式不对：%s（期望 %s）", rel, c.Format, f)
		}
		if len(c.Keys) == 0 {
			t.Fatalf("%s 没声明键路径", rel)
		}
	}
}

// TestMCPEntryUsesAbsoluteDB 接线里写进去的库路径必须是绝对路径。
//
// 为什么钉这条：harness 在自己的 cwd 里 spawn mnemo，`--db ./mnemo.db` 会让每个 agent
// 各建一个空库 —— 召回静默 0 命中，而 /health、`mnemo status` 全正常。
// 这一类（幽灵库）已经咬过两次（2026-11 与 2026-11-27 memory_search 那次）。
func TestMCPEntryUsesAbsoluteDB(t *testing.T) {
	entry := mcpEntry("/usr/local/bin/mnemo", "./mnemo.db", "pi")
	args, ok := entry["args"].([]string)
	if !ok || len(args) != 3 || args[0] != "mcp" || args[1] != "--db" {
		t.Fatalf("args 形状不对：%#v", entry["args"])
	}
	if !filepath.IsAbs(args[2]) {
		t.Fatalf("库路径必须是绝对路径，实际 %q", args[2])
	}
	// 已经是绝对的不能被动（不能变成 cwd 下的怪路径）
	if got := mcpEntry("/usr/local/bin/mnemo", "/tmp/x.db", "pi")["args"].([]string)[2]; got != "/tmp/x.db" {
		t.Fatalf("绝对路径不该被改写，实际 %q", got)
	}
}

// TestMCPEntryPassesSessionForRemember pi 的 MCP 条目要带 MNEMO_SESSION=${PI_SESSION_ID}，
// 否则 `mode=remember` 永远拿不到来源会话 → 永远拒写。
//
// 别的 harness 不能写这条：它们不展开 ${VAR}，会把字面量当成会话 id 存进库
// （比拒写糟得多，expose 侧对未展开的占位符有专门检查）。
func TestMCPEntryPassesSessionForRemember(t *testing.T) {
	pi := mcpEntry("/usr/local/bin/mnemo", "/tmp/x.db", "pi")
	env, ok := pi["env"].(map[string]any)
	if !ok {
		t.Fatalf("pi 条目应该有 env：%#v", pi)
	}
	if got, _ := env["MNEMO_SESSION"].(string); got != "${PI_SESSION_ID}" {
		t.Fatalf("pi 条目应带 MNEMO_SESSION=${PI_SESSION_ID}，实际 %q", got)
	}
	other := mcpEntry("/usr/local/bin/mnemo", "/tmp/x.db", "Claude Code")
	if e, ok := other["env"].(map[string]any); ok {
		if _, has := e["MNEMO_SESSION"]; has {
			t.Fatalf("非 pi 的 harness 不该带 MNEMO_SESSION（不会展开 ${VAR}）：%#v", e)
		}
	}
}

// TestSameFileSymlink 默认库换成指向真库的软链时，不该被报成"两个库"。
func TestSameFileSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.db")
	if err := os.WriteFile(real, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("平台不支持软链: %v", err)
	}
	if !sameFile(link, real) {
		t.Fatal("软链应判定为同一个文件")
	}
	other := filepath.Join(dir, "other.db")
	if err := os.WriteFile(other, []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sameFile(real, other) {
		t.Fatal("两个不同文件不该判成同一个")
	}
	if sameFile(filepath.Join(dir, "没这个"), real) {
		t.Fatal("不存在的路径不该判成同一个")
	}
}

// TestSameMCPServerComparesEnv 比对必须包含 env：只比 command/args 时，
// 新增的环境变量（如 MNEMO_SESSION）永远不会写进已有的 MCP 条目 —— 老用户升级后
// setup 报"已有条目，未改"，而对应功能（remember）一直拒绝写入。
func TestSameMCPServerComparesEnv(t *testing.T) {
	want := mcpEntry("/usr/local/bin/mnemo", "/tmp/x.db", "pi")
	cur := mcpEntry("/usr/local/bin/mnemo", "/tmp/x.db", "pi")
	if !sameMCPServer(cur, want) {
		t.Fatal("一模一样的条目应判定为相同")
	}
	// 模拟老安装：env 里少了 MNEMO_SESSION
	old := map[string]any{}
	for k, v := range cur {
		old[k] = v
	}
	oldEnv := map[string]any{}
	for k, v := range cur["env"].(map[string]any) {
		if k != "MNEMO_SESSION" {
			oldEnv[k] = v
		}
	}
	old["env"] = oldEnv
	if sameMCPServer(old, want) {
		t.Fatal("env 少了 MNEMO_SESSION 应判定为需要重写")
	}
	// 值不同也要重写
	changed := map[string]any{}
	for k, v := range cur {
		changed[k] = v
	}
	envChanged := map[string]any{}
	for k, v := range cur["env"].(map[string]any) {
		envChanged[k] = v
	}
	envChanged["MNEMO_SESSION"] = "写死的会话 id"
	changed["env"] = envChanged
	if sameMCPServer(changed, want) {
		t.Fatal("env 值不同应判定为需要重写")
	}
}

// TestDoctorNoWarnWhenLocalDBIsSymlink 当前目录的 ./mnemo.db 只是软链到体检的那个库时，
// 不该报"当前目录另有一个库"。
//
// 为什么要钉：本机 ~/.mnemo/mnemo.db 就是指到工作目录里那个库的软链，只比字符串路径时
// 每次体检都在报这条假阳性 —— 假阳性多了，真阳性（真的两个库，召回永远空）就没人看了。
func TestDoctorNoWarnWhenLocalDBIsSymlink(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	local := filepath.Join(dir, "mnemo.db")
	if err := os.Symlink(dbPath, local); err != nil {
		t.Skipf("平台不支持软链: %v", err)
	}
	t.Chdir(dir)
	out, err := runCLI(t, "doctor", "--db", dbPath)
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	if strings.Contains(out, "当前目录另有一个") {
		t.Fatalf("软链到同一个库不该报重复库：\n%s", out)
	}
}
