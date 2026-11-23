package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// llm 的自动流水线（2026-11-28）：两段式能力以前只能靠人照提示抄命令，
// 结果长期是空的。这里守三条：闸门怎么说、没待处理时不许调模型、有活时真的跑完三段。

// TestLLMStatusBlockers 状态页必须把"为什么不能跑"说清楚（档位 / 能力开关 / llm_cmd 三档）。
func TestLLMStatusBlockers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_LLM_CMD", "")

	dbPath, _ := fixtureDB(t)
	t.Setenv("MNEMO_TIER", "pro")

	out, err := runCLI(t, "llm", "status", "--db", dbPath)
	if err != nil {
		t.Fatalf("llm status: %v\n%s", err, out)
	}
	for _, key := range []string{"fact-extract", "synth-generate", "card-refine", "page-llm"} {
		if !strings.Contains(out, key) {
			t.Fatalf("状态里缺 %s：\n%s", key, out)
		}
	}
	if !strings.Contains(out, "能力没开") {
		t.Fatalf("没开的能力要说“能力没开”：\n%s", out)
	}

	// 开了能力但没配 llm_cmd：闸门要换一句（否则用户会以为开了就能跑）
	if out, err := runCLI(t, "model", "on", "synth-generate", "--db", dbPath); err != nil {
		t.Fatalf("model on: %v\n%s", err, out)
	}
	out, _ = runCLI(t, "llm", "status", "--db", dbPath)
	if !strings.Contains(out, "没配 LLM 通道") {
		t.Fatalf("开了能力但没配通道时应报“没配 LLM 通道”（二选一说明）：\n%s", out)
	}
	// 配了之后这一项应变成可以跑
	if out, err := runCLI(t, "model", "set", "llm_cmd", "/bin/echo {in} {out}", "--db", dbPath); err != nil {
		t.Fatalf("model set: %v\n%s", err, out)
	}
	out, _ = runCLI(t, "llm", "status", "--db", dbPath)
	if !strings.Contains(out, "✓ 可以跑") {
		t.Fatalf("配完应显示可跑：\n%s", out)
	}

	// base 档：一律不许碰模型，闸门要说档位而不是命令
	t.Setenv("MNEMO_TIER", "base")
	out, _ = runCLI(t, "llm", "status", "--db", dbPath)
	if !strings.Contains(out, "base 档不调模型") {
		t.Fatalf("base 档要给档位提示：\n%s", out)
	}
}

// TestLLMRunSkipsWhenNothingPending 没有待处理时**不许执行 llm_cmd**。
//
// 用一条不存在的命令当批处理：一旦被执行，输出里必然出现“批处理失败”，这条测试就会红。
// 选 fact-extract 是因为 fixture 的会话事件数远不到 20，待处理恒为 0。
func TestLLMRunSkipsWhenNothingPending(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_LLM_CMD", "")
	t.Setenv("MNEMO_TIER", "pro")

	dbPath, _ := fixtureDB(t)
	for _, args := range [][]string{
		{"model", "on", "fact-extract"},
		{"model", "set", "llm_cmd", "/nonexistent-mnemo-batch {in} {out}"},
	} {
		if out, err := runCLI(t, append(args, "--db", dbPath)...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	out, err := runCLI(t, "llm", "run", "--db", dbPath, "--only", "fact-extract")
	if err != nil {
		t.Fatalf("llm run: %v\n%s", err, out)
	}
	if strings.Contains(out, "失败") {
		t.Fatalf("没有待处理时不该去执行批处理：\n%s", out)
	}
	if !strings.Contains(out, "没有待处理") {
		t.Fatalf("应报没有待处理：\n%s", out)
	}
}

// TestLLMRunEndToEnd 有活时三段都要跑通：export → 批处理 → import，且合成问真的进库。
func TestLLMRunEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("用 /bin/sh 造批处理，Windows 上跳过")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_LLM_CMD", "")
	t.Setenv("MNEMO_TIER", "pro")

	dbPath := filepath.Join(home, "db", "mnemo.db")
	// 一条会话：标题够长（≥8）且有 ≥3 条事件 → 进 doc2query 候选队列
	nd := filepath.Join(home, "s.ndjson")
	lines := []string{
		`{"role":"user","text":"沙箱里跑构建脚本总失败 permission denied","ts":1700000000000}`,
		`{"role":"assistant","text":"结论：构建脚本统一用 sh 显式调用。","ts":1700000001000}`,
		`{"role":"tool","kind":"tool_call","tool":"bash","text":"sh /tmp/build.sh","ts":1700000002000}`,
	}
	if err := os.WriteFile(nd, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "ingest", "--db", dbPath, "--file", nd,
		"--session-id", "s-llm", "--project", "/repo/demo", "--title", "沙箱构建脚本失败排查与统一改法"); err != nil {
		t.Fatalf("ingest: %v\n%s", err, out)
	}
	for _, args := range [][]string{
		{"model", "on", "synth-generate"},
		{"model", "set", "llm_cmd", "/bin/sh " + writeFakeLLM(t) + " {in} {out}"},
	} {
		if out, err := runCLI(t, append(args, "--db", dbPath)...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}

	out, err := runCLI(t, "llm", "run", "--db", dbPath, "--only", "synth-generate")
	if err != nil {
		t.Fatalf("llm run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "合成问：已处理") {
		t.Fatalf("应报已处理：\n%s", out)
	}

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM session_queries WHERE source='doc2query'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("批处理产出的合成问没进库")
	}
	// 再跑一次：已覆盖的会话不该重复进队列（幂等）
	out, _ = runCLI(t, "llm", "run", "--db", dbPath, "--only", "synth-generate")
	if !strings.Contains(out, "没有待处理") {
		t.Fatalf("第二轮应报没有待处理：\n%s", out)
	}
}

// writeFakeLLM 造一个"读 {in}、按行数写 {out}"的批处理脚本。
func writeFakeLLM(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-llm.sh")
	script := `#!/bin/sh
python3 - "$1" "$2" <<'PY'
import json,sys
ins=[json.loads(l) for l in open(sys.argv[1]) if l.strip()]
with open(sys.argv[2],'w') as f:
    for i,_ in enumerate(ins):
        f.write(json.dumps({"i":i,"ok":True,"out":"- 沙箱构建脚本为什么失败\n- 沙箱构建怎么改"},ensure_ascii=False)+"\n")
PY
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeChatServer 一个最小 OpenAI 兼容端点：每次调用回一段固定文本，并记调用次数。
func fakeChatServer(t *testing.T, calls *int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{
				"content": "- 沙箱构建脚本为什么失败\n- 沙箱构建怎么改"}}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestLLMEndpointChannel 配了 llm_endpoint + llm_model 就能跑，不必写批处理脚本。
//
// 这条守的是方案 C 的核心：两条通道产出同一个 {in,out} 契约，回写逻辑不分叉。
func TestLLMEndpointChannel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_LLM_CMD", "")
	t.Setenv("MNEMO_TIER", "pro")

	dbPath := filepath.Join(home, "db", "mnemo.db")
	nd := filepath.Join(home, "s.ndjson")
	lines := []string{
		`{"role":"user","text":"沙箱里跑构建脚本总失败","ts":1700000000000}`,
		`{"role":"assistant","text":"结论：统一用 sh 显式调用。","ts":1700000001000}`,
		`{"role":"tool","kind":"tool_call","tool":"bash","text":"sh /tmp/build.sh","ts":1700000002000}`,
	}
	if err := os.WriteFile(nd, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "ingest", "--db", dbPath, "--file", nd,
		"--session-id", "s-ep", "--project", "/repo/demo", "--title", "沙箱构建脚本失败排查与统一改法"); err != nil {
		t.Fatalf("ingest: %v\n%s", err, out)
	}

	var calls int32
	srv := fakeChatServer(t, &calls)
	for _, args := range [][]string{
		{"model", "on", "synth-generate"},
		{"model", "set", "llm_endpoint", srv.URL + "/v1"},
		{"model", "set", "llm_model", "fake-chat"},
	} {
		if out, err := runCLI(t, append(args, "--db", dbPath)...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}

	// 探活：真的发一次最小请求
	if out, err := runCLI(t, "model", "test", "synth-generate", "--db", dbPath); err != nil {
		t.Fatalf("model test: %v\n%s", err, out)
	} else if !strings.Contains(out, "通道 endpoint 可用") {
		t.Fatalf("探活应报告 endpoint 通道：\n%s", out)
	}
	// 状态页要显示通道与上限（直接决定花多少钱）
	if out, _ := runCLI(t, "llm", "status", "--db", dbPath); !strings.Contains(out, "通道：endpoint") {
		t.Fatalf("状态页应显示端点通道：\n%s", out)
	}

	out, err := runCLI(t, "llm", "run", "--db", dbPath, "--only", "synth-generate")
	if err != nil {
		t.Fatalf("llm run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "合成问：已处理") {
		t.Fatalf("应报已处理：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM session_queries WHERE source='doc2query'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("端点通道的产物没进库")
	}
}

// TestLLMCmdBeatsEndpoint 两条通道都配时走 llm_cmd（更可控：谁执行谁付费、可审计）。
func TestLLMCmdBeatsEndpoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("用 /bin/sh 造批处理，Windows 上跳过")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_LLM_CMD", "")
	t.Setenv("MNEMO_TIER", "pro")

	dbPath := filepath.Join(home, "db", "mnemo.db")
	nd := filepath.Join(home, "s.ndjson")
	lines := []string{
		`{"role":"user","text":"沙箱里跑构建脚本总失败","ts":1700000000000}`,
		`{"role":"assistant","text":"结论：统一用 sh 显式调用。","ts":1700000001000}`,
		`{"role":"tool","kind":"tool_call","tool":"bash","text":"sh /tmp/build.sh","ts":1700000002000}`,
	}
	if err := os.WriteFile(nd, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "ingest", "--db", dbPath, "--file", nd,
		"--session-id", "s-pri", "--project", "/repo/demo", "--title", "沙箱构建脚本失败排查与统一改法"); err != nil {
		t.Fatalf("ingest: %v\n%s", err, out)
	}

	var calls int32
	srv := fakeChatServer(t, &calls)
	for _, args := range [][]string{
		{"model", "on", "synth-generate"},
		{"model", "set", "llm_cmd", "/bin/sh " + writeFakeLLM(t) + " {in} {out}"},
		{"model", "set", "llm_endpoint", srv.URL + "/v1"},
		{"model", "set", "llm_model", "fake-chat"},
	} {
		if out, err := runCLI(t, append(args, "--db", dbPath)...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	if out, err := runCLI(t, "llm", "run", "--db", dbPath, "--only", "synth-generate"); err != nil {
		t.Fatalf("llm run: %v\n%s", err, out)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("配了 llm_cmd 就不该碰端点，实际上端点被调用了 %d 次", got)
	}
}
