package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeClaudeSettings 造一个 ~/.claude/settings.json（content 为空则不建文件）。
func writeClaudeSettings(t *testing.T, home, content string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "settings.json")
	if content != "" {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// claudeHookCommands 读回 settings.json 里的 UserPromptSubmit 命令列表。
func claudeHookCommands(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	var root struct {
		Hooks struct {
			UserPromptSubmit []struct {
				Hooks []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"UserPromptSubmit"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("解析: %v\n%s", err, raw)
	}
	var out []string
	for _, g := range root.Hooks.UserPromptSubmit {
		for _, h := range g.Hooks {
			out = append(out, h.Command)
		}
	}
	return out
}

// TestClaudeHookInstallIdempotent 装一次、再装一次：只能有一条钩子（2026-11-27 实测多写了一条）。
func TestClaudeHookInstallIdempotent(t *testing.T) {
	home := t.TempDir()
	path := writeClaudeSettings(t, home, `{"model":"x"}`)
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install: %v", err)
	}
	cmds := claudeHookCommands(t, path)
	if len(cmds) != 1 {
		t.Fatalf("应只有一条钩子，实际 %d：%v", len(cmds), cmds)
	}
	if !strings.Contains(cmds[0], "inject --db /tmp/a.db") || !strings.Contains(cmds[0], "--stdin-json prompt") {
		t.Fatalf("命令形状不对：%q", cmds[0])
	}
	// 第二次：既不加也不改
	before, _ := os.ReadFile(path)
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install2: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatalf("重复 setup 不该改动文件：\n前 %s\n后 %s", before, after)
	}
	// 用户的其它键要留着
	if !strings.Contains(string(after), `"model"`) {
		t.Fatal("改写时把用户自己的键丢了")
	}
}

// TestClaudeHookKeepsForeign 用户自己的钩子不能被碰；旧的 mnemo 钩子要被替换成新路径（且只留一条）。
func TestClaudeHookKeepsForeign(t *testing.T) {
	home := t.TempDir()
	path := writeClaudeSettings(t, home, `{
	  "hooks": {"UserPromptSubmit": [
	    {"hooks": [{"type": "command", "command": "/usr/bin/echo user-own"}]},
	    {"hooks": [
	      {"type": "command", "command": "/old/path/mnemo inject --db /old.db --budget 1200 --stdin-json prompt"},
	      {"type": "command", "command": "/old/path/mnemo inject --db /old.db --budget 1200 --stdin-json prompt"}
	    ]}
	  ]}
	}`)
	if err := installClaudeHook(os.Stdout, home, "/tmp/new.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install: %v", err)
	}
	cmds := claudeHookCommands(t, path)
	var foreign, ours int
	for _, c := range cmds {
		switch {
		case c == "/usr/bin/echo user-own":
			foreign++
		case strings.Contains(c, "/tmp/new.db"):
			ours++
		default:
			t.Fatalf("残留了旧钩子：%q", c)
		}
	}
	if foreign != 1 || ours != 1 {
		t.Fatalf("用户钩子 %d 条（应 1）、mnemo 钩子 %d 条（应 1）：%v", foreign, ours, cmds)
	}
}

// TestClaudeHookBrokenJSON 解析不了就一个字节都不动（不猜用户的格式）。
func TestClaudeHookBrokenJSON(t *testing.T) {
	home := t.TempDir()
	path := writeClaudeSettings(t, home, `{"hooks": `)
	before, _ := os.ReadFile(path)
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err == nil {
		t.Fatal("坏 JSON 应报错而不是硬写")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("坏 JSON 的文件被改了")
	}
}

// TestClaudeHookSkipWithoutClaude 没装 Claude Code 就不创建 ~/.claude。
func TestClaudeHookSkipWithoutClaude(t *testing.T) {
	home := t.TempDir()
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
		t.Fatal("没装 Claude Code 时不该创建 ~/.claude")
	}
}

// TestClaudeHookShellEscapesPaths 路径含空格/引号时必须做 POSIX shell 转义，
// 否则会注入/截断钩子命令；安全路径保持原样（doctor 的字符串比较口径不变）。
func TestClaudeHookShellEscapesPaths(t *testing.T) {
	cmd := claudeCompactHookCommand("/opt/my app/mnemo", "/tmp/a'b.db")
	if !strings.Contains(cmd, `'/opt/my app/mnemo' inject --db '/tmp/a'\''b.db'`) {
		t.Fatalf("转义后的命令形状不对：%q", cmd)
	}
	if !strings.Contains(cmd, claudeHookMarker) {
		t.Fatalf("转义后的命令必须仍能被 marker 认出：%q vs %q", cmd, claudeHookMarker)
	}
	if got := claudeHookCommand("/usr/local/bin/mnemo", "/tmp/a.db"); strings.Contains(got, "'") {
		t.Fatalf("安全路径不该加引号：%q", got)
	}
}

// TestInjectStdinJSON harness 钩子事件是 JSON：从指定字段取查询，解析不了就静默。
func TestInjectStdinJSON(t *testing.T) {
	if got := jsonField(`{"prompt":"沙箱里跑构建总失败","session_id":"x"}`, "prompt"); got != "沙箱里跑构建总失败" {
		t.Fatalf("顶层字段没取到：%q", got)
	}
	if got := jsonField(`{"payload":{"prompt":"包一层的"}}`, "prompt"); got != "包一层的" {
		t.Fatalf("内层字段没取到：%q", got)
	}
	for _, bad := range []string{`not json`, `{}`, `{"prompt":123}`, ``} {
		if got := jsonField(bad, "prompt"); got != "" {
			t.Fatalf("%q 应返回空串（这轮不注入），实际 %q", bad, got)
		}
	}
}
