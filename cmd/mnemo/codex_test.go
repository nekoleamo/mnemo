package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 一份真形状的 Codex rollout（字段与 openai/codex 的写入端一致：rollout_payload.rs）。
const codexFixtureCLI = `{"timestamp":"2026-10-15T11:41:45.000Z","type":"session_meta","payload":{"session_id":"22223333-4444-5555-6666-777788889999","id":"22223333-4444-5555-6666-777788889999","timestamp":"2026-10-15T11:41:45.000Z","cwd":"/work/api"}}
{"timestamp":"2026-10-15T11:41:47.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"把迁移脚本改成幂等"}]}}
{"timestamp":"2026-10-15T11:41:49.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"先看迁移脚本"}]}}
{"timestamp":"2026-10-15T11:41:50.000Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":[\"cat\",\"migrate.sql\"]}","call_id":"c1"}}
{"timestamp":"2026-10-15T11:41:51.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"CREATE TABLE t(id int);"}}
`

// TestCodexSetupAndIndex F7：codex 是「只写一份 yaml」接进来的源 —— 探测、登记、首索引、
// 召回全链路都要真走通（格式取自 codex 写入端源码，不是猜的）。
func TestCodexSetupAndIndex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "1")
	t.Setenv("CODEX_HOME", "") // 走默认 ~/.codex
	t.Setenv("MNEMO_CLAUDE_ROOT", filepath.Join(home, "nope-claude"))
	t.Setenv("MNEMO_PI_ROOT", filepath.Join(home, "nope-pi"))

	dir := filepath.Join(home, ".codex", "sessions", "2026", "10", "15")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "rollout-2026-10-15T11-41-45-22223333-4444-5555-6666-777788889999.jsonl"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(codexFixtureCLI), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "db", "mnemo.db")

	out, err := runCLI(t, "setup", "--db", dbPath, "--no-mcp")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Codex CLI") {
		t.Fatalf("setup 没探测到 codex：\n%s", out)
	}
	if !strings.Contains(out, "源 codex：文件 1") {
		t.Fatalf("setup 没索引 codex 的 rollout：\n%s", out)
	}

	out, err = runCLI(t, "sessions", "ls", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("sessions ls: %v\n%s", err, out)
	}
	if !strings.Contains(out, "22223333-4444-5555-6666-777788889999") {
		t.Fatalf("会话没入库：\n%s", out)
	}
	out, err = runCLI(t, "recall", "migrate.sql", "--db", dbPath)
	if err != nil && !strings.Contains(err.Error(), "没有命中") {
		t.Fatalf("recall: %v\n%s", err, out)
	}
	if !strings.Contains(out, "migrate.sql") {
		t.Fatalf("召回不到 codex 的命令：\n%s", out)
	}
}

// TestCodexHomeRelocation CODEX_HOME 指到别处时源根目录跟着走
// （yaml 写的是 ${CODEX_HOME:-~/.codex}/sessions）。
func TestCodexHomeRelocation(t *testing.T) {
	home := t.TempDir()
	custom := filepath.Join(t.TempDir(), "codex-home")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", custom)

	dir := filepath.Join(custom, "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-10-15T11-41-45-22223333-4444-5555-6666-777788889999.jsonl"),
		[]byte(codexFixtureCLI), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "db", "mnemo.db")
	out, err := runCLI(t, "index", "--db", dbPath, "--source", "codex")
	if err != nil {
		t.Fatalf("index codex: %v\n%s", err, out)
	}
	if !strings.Contains(out, "根="+dir) {
		t.Fatalf("CODEX_HOME 没被展开：\n%s", out)
	}
	if !strings.Contains(out, "新增会话 1") {
		t.Fatalf("应索引到 1 个会话：\n%s", out)
	}
}
