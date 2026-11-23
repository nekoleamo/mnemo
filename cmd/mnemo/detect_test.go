package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAutoDetectFirstIndex 零介入的第一步：**没跑过 init 也要能用**。
//
// 这是 P0-2 的验收口径：只配了 MCP（或直接跑 inject）的人永远不会去 `mnemo init --pi-root`，
// 采集源为空则库里永远 0 会话、召回永远是空结果，而且不报错。
// 现在由维护入口自己探测 + 登记 + 首索引。
func TestAutoDetectFirstIndex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // os.UserHomeDir 在 darwin/linux 读 $HOME
	t.Setenv("MNEMO_AUTODETECT", "1")

	root := filepath.Join(home, ".pi", "agent", "sessions", "--tmp-proj--")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	sess := filepath.Join(root, "2026-09-01T00-00-00-000Z_01cli0000-aaaa-bbbb-cccc-dddddddddddd.jsonl")
	if err := os.WriteFile(sess, []byte(cliFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "db", "mnemo.db")

	// 没有任何 init：直接维护 → 自动登记 pi 源 + 首索引
	out, err := runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain: %v\n%s", err, out)
	}
	if !strings.Contains(out, "自动登记采集源：pi") {
		t.Fatalf("应自动登记 pi 源：\n%s", out)
	}
	if !strings.Contains(out, "新增会话 1") {
		t.Fatalf("应完成首索引：\n%s", out)
	}

	// status --json：会话数与源都在
	out, err = runCLI(t, "status", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	var st struct {
		Counts  struct{ Sessions, Events int }
		Sources []struct{ ID string }
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("status json: %v\n%s", err, out)
	}
	if st.Counts.Sessions != 1 || st.Counts.Events == 0 {
		t.Fatalf("首索引后应有 1 会话与事件：%+v", st.Counts)
	}
	if len(st.Sources) != 1 || st.Sources[0].ID != "pi" {
		t.Fatalf("应只有 pi 一个源：%+v", st.Sources)
	}

	// 第二轮维护：源已登记，不该重复"自动登记"
	out, err = runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain2: %v\n%s", err, out)
	}
	if strings.Contains(out, "自动登记采集源") {
		t.Fatalf("已登记过的库不该重复探测：\n%s", out)
	}
}

// TestAutoDetectDisabledMNEMO_AUTODETECT=0 时一个源都不登记（CI / 单测的开关）。
func TestAutoDetectDisabled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "0")
	root := filepath.Join(home, ".pi", "agent", "sessions", "--tmp-proj--")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "db", "mnemo.db")
	out, err := runCLI(t, "maintain", "--db", dbPath, "--force")
	if err != nil {
		t.Fatalf("maintain: %v\n%s", err, out)
	}
	if strings.Contains(out, "自动登记采集源") {
		t.Fatalf("MNEMO_AUTODETECT=0 不该探测：\n%s", out)
	}
}
