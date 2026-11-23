package main

import (
	"strings"
	"testing"
)

// TestIngestStdinFromAnotherHarness 通用入口：外部 harness 的 turn 流写进来之后，
// 与 pi/claude 采集的会话完全同构 —— 同一张 events 表、同一套召回、同一份记忆。
func TestIngestStdinFromAnotherHarness(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	stream := strings.Join([]string{
		`{"session_id":"cursor-001","project":"/tmp/demo","role":"user","ts":1795000000000,"text":"沙箱里跑构建脚本总失败","title":"构建排查"}`,
		`{"role":"assistant","ts":"2026-11-24T10:00:05Z","text":"改用 tools/sandbox.sh 跑，别直跑宿主"}`,
		`{"role":"tool","tool":"bash","kind":"tool_call","text":"tools/sandbox.sh go build ./..."}`,
		`{"role":"tool","kind":"tool_result","text":"Error: MISSING_EXPORT: 构建产物缺少导出符号","exit_code":1}`,
	}, "\n") + "\n"

	out, err := runCLIStdin(t, stream, "ingest", "--db", dbPath, "--source", "cursor", "--harness", "cursor")
	if err != nil {
		t.Fatalf("ingest: %v\n%s", err, out)
	}
	if !strings.Contains(out, "新增事件 4 条") {
		t.Fatalf("统计不对:\n%s", out)
	}
	// 事件能被召回（与 pi 的会话混在一起）
	if out, err := runCLI(t, "recall", "--db", dbPath, "沙箱 构建"); err != nil || !strings.Contains(out, "cursor-0") {
		t.Fatalf("外部 harness 的事件召回不到 (err=%v):\n%s", err, out)
	}
	// 工具事件带 path/exit_code 也要落库（fix/blame 依赖它们）
	if out, err := runCLI(t, "recall", "--db", dbPath, "MISSING_EXPORT"); err != nil || !strings.Contains(out, "cursor-0") {
		t.Fatalf("tool_result 召回不到 (err=%v):\n%s", err, out)
	}

	// 幂等：同一段再喂一次不新增
	out, err = runCLIStdin(t, stream, "ingest", "--db", dbPath, "--source", "cursor", "--harness", "cursor")
	if err != nil || !strings.Contains(out, "新增事件 0 条") {
		t.Fatalf("重复写入不幂等 (err=%v):\n%s", err, out)
	}
}

// TestIngestFallbacks 缺字段时的兜底：没有 session_id 用 --session-id，再没有就用「源-当天」；
// 坏行只跳过不整体失败；空正文不写（会在 FTS 里制造噪声）。
func TestIngestFallbacks(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	stream := strings.Join([]string{
		`{"role":"user","text":"今天改了一下 wrapper"}`,
		`{"role":"user","text":"   "}`,
		`这不是 JSON`,
	}, "\n") + "\n"
	out, err := runCLIStdin(t, stream, "ingest", "--db", dbPath, "--source", "other", "--session-id", "hook-1")
	if err != nil {
		t.Fatalf("ingest: %v\n%s", err, out)
	}
	if !strings.Contains(out, "新增事件 1 条") || !strings.Contains(out, "坏行 1") {
		t.Fatalf("坏行/空正文处理不对:\n%s", out)
	}
	// 会话 id 用了 --session-id
	if out, err := runCLI(t, "recall", "--db", dbPath, "wrapper"); err != nil || !strings.Contains(out, "hook-1") {
		t.Fatalf("--session-id 兜底失败 (err=%v):\n%s", err, out)
	}
}
