package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// claudeGroup settings.json 里的一条 hook 分组（matcher + 命令列表）。
type claudeGroup struct {
	Matcher string `json:"matcher"`
	Hooks   []struct {
		Command string `json:"command"`
	} `json:"hooks"`
}

// claudeHookGroups 读回 settings.json 里某个事件的分组。
func claudeHookGroups(t *testing.T, path, event string) []claudeGroup {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	var root struct {
		Hooks map[string][]claudeGroup `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("解析: %v\n%s", err, raw)
	}
	return root.Hooks[event]
}

// TestClaudeHookDualInstall P2：一次 install 同时写 UserPromptSubmit(per_turn) 与
// SessionStart(matcher=compact, session_start)；重复 install 不改文件；用户自有钩子保留。
func TestClaudeHookDualInstall(t *testing.T) {
	home := t.TempDir()
	path := writeClaudeSettings(t, home, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"/usr/bin/echo own"}]}]}}`)
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"matcher": "compact"`) {
		t.Fatalf("SessionStart 应带 matcher=compact：\n%s", raw)
	}
	if !strings.Contains(string(raw), "--hook session_start") {
		t.Fatalf("缺 session_start 钩子命令：\n%s", raw)
	}
	if !strings.Contains(string(raw), "--hook per_turn") {
		t.Fatalf("缺 per_turn 钩子命令：\n%s", raw)
	}
	if !strings.Contains(string(raw), "/usr/bin/echo own") {
		t.Fatalf("用户自有 SessionStart 钩子被删了：\n%s", raw)
	}
	before := string(raw)
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install2: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != before {
		t.Fatalf("重复 install 不该改文件：\n前 %s\n后 %s", before, after)
	}
	// 用户钩子 + 我们那条 = SessionStart 命令共 2 条
	n := 0
	for _, g := range claudeHookGroups(t, path, "SessionStart") {
		n += len(g.Hooks)
	}
	if n != 2 {
		t.Fatalf("SessionStart 应恰好 2 条命令（用户 1 + mnemo 1），实际 %d：%s", n, after)
	}
}

// TestClaudeHookUpgradeAddsCompact 旧版只装了 per_turn：再 setup 应补上 SessionStart(compact) 那条，
// 且 per_turn 那条不重复。
func TestClaudeHookUpgradeAddsCompact(t *testing.T) {
	home := t.TempDir()
	path := writeClaudeSettings(t, home, `{
	  "hooks": {"UserPromptSubmit": [{"hooks": [{"type": "command",
	    "command": "/usr/local/bin/mnemo inject --db /tmp/a.db --budget 1200 --hook per_turn --stdin-json prompt"}]}]}
	}`)
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Count(string(raw), "--hook per_turn") != 1 {
		t.Fatalf("per_turn 钩子应仍只有 1 条：\n%s", raw)
	}
	if !strings.Contains(string(raw), "--hook session_start") || !strings.Contains(string(raw), `"matcher": "compact"`) {
		t.Fatalf("应补上 SessionStart(matcher=compact) 钩子：\n%s", raw)
	}
}

// TestClaudeHookCompactMatcherFixed 我们的 SessionStart 钩子挂在错 matcher 下（比如没有 matcher）→ 修成 compact。
func TestClaudeHookCompactMatcherFixed(t *testing.T) {
	home := t.TempDir()
	path := writeClaudeSettings(t, home, `{
	  "hooks": {"SessionStart": [{"hooks": [{"type": "command",
	    "command": "/usr/local/bin/mnemo inject --db /tmp/a.db --budget 1200 --hook session_start --stdin-json prompt"}]}]}
	}`)
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Count(string(raw), "--hook session_start") != 1 {
		t.Fatalf("session_start 钩子应仍只有 1 条：\n%s", raw)
	}
	if !strings.Contains(string(raw), `"matcher": "compact"`) {
		t.Fatalf("缺 matcher=compact 应补上：\n%s", raw)
	}
	var sb strings.Builder
	checkClaudeHook(&sb, func(string, ...any) { sb.WriteString("OK\n") }, home, "/tmp/a.db", "/usr/local/bin/mnemo")
	if !strings.Contains(sb.String(), "OK") {
		t.Fatalf("doctor 应认已安装：%s", sb.String())
	}
}

// TestClaudeHookUserSubstringNotSwallowed 用户钩子命令里含 ` inject --db ` 子串（但可执行文件
// 不是 mnemo）时不能被当成我们的钩子误改/误删（2027-01-01 债务：hook-marker 松绑）。
func TestClaudeHookUserSubstringNotSwallowed(t *testing.T) {
	home := t.TempDir()
	const userCmd = "/opt/foo inject --db /tmp/x --stdin-json prompt"
	const userCmd2 = "echo mnemo inject --db /tmp/y"
	path := writeClaudeSettings(t, home, `{
	  "hooks": {"UserPromptSubmit": [{"hooks": [
	    {"type": "command", "command": "`+userCmd+`"},
	    {"type": "command", "command": "`+userCmd2+`"}
	  ]}]}
	}`)
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), userCmd) || !strings.Contains(string(raw), userCmd2) {
		t.Fatalf("用户含同名子串的钩子被吞了：\n%s", raw)
	}
	// 用户 2 条 + mnemo 1 条 = UserPromptSubmit 共 3 条命令
	n := 0
	for _, g := range claudeHookGroups(t, path, "UserPromptSubmit") {
		n += len(g.Hooks)
	}
	if n != 3 {
		t.Fatalf("UserPromptSubmit 应恰好 3 条命令（用户 2 + mnemo 1），实际 %d：%s", n, raw)
	}
	// 重复 install 仍幂等（不会把用户钩子当重复项丢掉）
	if err := installClaudeHook(os.Stdout, home, "/tmp/a.db", "/usr/local/bin/mnemo", false); err != nil {
		t.Fatalf("install2: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(raw) {
		t.Fatalf("重复 install 不该改文件：\n前 %s\n后 %s", raw, after)
	}
}
