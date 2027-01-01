package sources

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 语料：pi / claude 两份真实形状 + 各种边角（老格式纯字符串、坏行、未知类型、空入参）。
// golden 是**老 adapter 删掉之前**用它们跑出来的结果，所以它同时锁住了「换驱动行为不变」。
var piFixture = `{"type":"session","version":"1","id":"01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","timestamp":1789000000000,"cwd":"/tmp/proj"}
{"type":"message","timestamp":1789000001000,"message":{"role":"user","timestamp":1789000001000,"content":[{"type":"text","text":"把构建脚本改成增量索引"}]}}
{"type":"message","timestamp":1789000002000,"message":{"role":"assistant","timestamp":1789000002000,"content":[{"type":"thinking","thinking":"内部推测不落库"},{"type":"text","text":"先看 build.sh"},{"type":"toolCall","name":"bash","id":"c1","arguments":{"command":"cat build.sh"}}]}}
{"type":"message","timestamp":1789000003000,"message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","isError":false,"details":{"exitCode":0},"content":[{"type":"text","text":"#!/bin/sh\necho hi"}]}}
{"type":"message","timestamp":"2026-01-08T07:18:07.000Z","message":{"role":"user","content":"老格式的纯字符串内容"}}
{"type":"message","timestamp":1789000005000,"message":{"role":"assistant","content":"老格式的助手回复"}}
{"type":"message","timestamp":1789000006000,"message":{"role":"toolResult","toolName":"bash","isError":true,"content":[{"type":"text","text":"boom"}]}}
{"type":"message","timestamp":1789000007000,"message":{"role":"toolResult","toolName":"bash","isError":true,"details":{"exit_code":2},"content":[{"type":"text","text":"denied"}]}}
{"type":"message","timestamp":1789000008000,"message":{"role":"system","content":[{"type":"text","text":"系统提示不落库"}]}}
{"type":"other","timestamp":1789000009000,"payload":{"x":1}}
{"type":"message","timestamp":1789000010000,"message":{"role":"assistant","content":[{"type":"toolCall","name":"bash","arguments":{}}]}}
{"not json at all
`

var claudeFixture = `{"parentUuid":null,"cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","version":"2.1.1","type":"user","message":{"role":"user","content":"把构建脚本改成增量索引"},"uuid":"u1","timestamp":"2026-01-08T07:18:02.948Z"}
{"parentUuid":"u1","cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"先看 build.sh"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"cat build.sh"}}]},"uuid":"a1","timestamp":"2026-01-08T07:18:05.100Z"}
{"parentUuid":"a1","cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":false,"content":[{"type":"text","text":"#!/bin/sh\necho hi"}]}]},"uuid":"u2","timestamp":"2026-01-08T07:18:06.000Z"}
{"parentUuid":"u2","cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"system","message":{"role":"system","content":"内部提示不落库"},"uuid":"s1","timestamp":"2026-01-08T07:18:07.000Z"}
{"parentUuid":"u2","cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"纯字符串的工具结果"},{"type":"text","text":"第一段"},{"type":"text","text":"第二段"},{"type":"image","source":{}}]},"uuid":"u3","timestamp":"2026-01-08T07:18:08.000Z"}
{"cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"推测不落库"},{"type":"tool_use","id":"t3","name":"Edit","input":{"file_path":"/Users/x/proj/a.go","old_string":"a","new_string":"b"}}]},"uuid":"a2","timestamp":"2026-01-08T07:18:09.000Z"}
{"cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"summary","summary":"会话摘要行","timestamp":"2026-01-08T07:18:10.000Z"}
{"cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"user","message":{"role":"user","content":"字符串内容的老格式用户消息"},"timestamp":"2026-01-08T07:18:11.000Z"}
{"cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"assistant","message":{"role":"assistant","content":"字符串内容的老格式助手消息"},"timestamp":"2026-01-08T07:18:12.000Z"}
`

// codexFixture 按 openai/codex 的 rollout 写入端构造（codex-rs/history/src/rollout_payload.rs）：
// 每行 {"timestamp","type","payload"}；正文在 response_item.payload（role + content 数组），
// 工具调用是同级的 function_call / custom_tool_call 行，结果在 *_output 的 output 字段。
var codexFixture = `{"timestamp":"2026-10-15T11:41:45.000Z","type":"session_meta","payload":{"session_id":"22223333-4444-5555-6666-777788889999","id":"22223333-4444-5555-6666-777788889999","timestamp":"2026-10-15T11:41:45.000Z","cwd":"/work/api","originator":"codex_cli_rs"}}
{"timestamp":"2026-10-15T11:41:46.000Z","type":"turn_context","payload":{"cwd":"/work/api","model":"gpt-5"}}
{"timestamp":"2026-10-15T11:41:47.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"把迁移脚本改成幂等"}]}}
{"timestamp":"2026-10-15T11:41:48.000Z","type":"response_item","payload":{"type":"reasoning","summary":[]}}
{"timestamp":"2026-10-15T11:41:49.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"先看迁移脚本"}]}}
{"timestamp":"2026-10-15T11:41:50.000Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":[\"cat\",\"migrate.sql\"]}","call_id":"c1"}}
{"timestamp":"2026-10-15T11:41:51.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"CREATE TABLE t(id int);"}}
{"timestamp":"2026-10-15T11:41:52.000Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","input":"*** Begin Patch\n*** End Patch","call_id":"c2"}}
{"timestamp":"2026-10-15T11:41:53.000Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c2","output":[{"type":"input_text","text":"patch applied"}]}}
{"timestamp":"2026-10-15T11:41:54.000Z","type":"event_msg","payload":{"type":"agent_message","message":"同一轮的重复流，不落库"}}
{"timestamp":"2026-10-15T11:41:55.000Z","type":"world_state","payload":{}}
`

func writeFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// indexSpec 建一个临时库、索引一个目录，返回库与统计。
func indexSpec(t *testing.T, specID, dir string) (*store.DB, Stats) {
	t.Helper()
	spec, ok := Get(specID)
	if !ok {
		t.Fatalf("缺 yaml 声明: %s", specID)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.UpsertSource(store.Source{ID: spec.ID, Kind: "jsonl", Root: dir}); err != nil {
		t.Fatal(err)
	}
	var c Cursor
	st, err := (Adapter{Spec: spec, Root: dir}).Index(db, &c)
	if err != nil {
		t.Fatal(err)
	}
	return db, st
}

// dump 库里所有会话与事件的可比较行文本。
func dump(t *testing.T, db *store.DB) []string {
	t.Helper()
	var out []string
	rows, err := db.R().Query(`SELECT id, COALESCE(source_id,''), COALESCE(harness,''), COALESCE(project,''),
		COALESCE(cwd,''), started_at, ended_at, turn_count, COALESCE(title,'')
		FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, src, h, proj, cwd, title string
		var started, ended int64
		var turns int
		if err := rows.Scan(&id, &src, &h, &proj, &cwd, &started, &ended, &turns, &title); err != nil {
			t.Fatal(err)
		}
		out = append(out, "S|"+strings.Join([]string{id, src, h, proj, cwd,
			itoa(started), itoa(ended), itoa(int64(turns)), title}, "|"))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sessions 失败（不能吞 rows.Err）：%v", err)
	}

	evs, err := db.R().Query(`SELECT session_id, turn_idx, ts, role, kind, text, COALESCE(tool_name,''),
		COALESCE(path,''), COALESCE(exit_code,-999) FROM events
		ORDER BY session_id, turn_idx, ts, role, kind, text, tool_name, path`)
	if err != nil {
		t.Fatal(err)
	}
	defer evs.Close()
	for evs.Next() {
		var sid, role, kind, text, tool, path string
		var turn, ts, exit int
		if err := evs.Scan(&sid, &turn, &ts, &role, &kind, &text, &tool, &path, &exit); err != nil {
			t.Fatal(err)
		}
		out = append(out, "E|"+strings.Join([]string{sid, itoa(int64(turn)), itoa(int64(ts)),
			role, kind, text, tool, path, itoa(int64(exit))}, "|"))
	}
	if err := evs.Err(); err != nil {
		t.Fatalf("遍历 events 失败（不能吞 rows.Err）：%v", err)
	}
	sort.Strings(out) // 会话行与事件行混排后统一排序，golden 才稳定
	return out
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestGolden 行为护栏：同一份语料逐字段等于「老 adapter 删掉之前」跑出来的 golden。
func TestGolden(t *testing.T) {
	update := os.Getenv("UPDATE_GOLDEN") == "1"
	for _, tc := range []struct{ id, name, fixture string }{
		{"pi", "2026-09-01T00-00-00-000Z_01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl", piFixture},
		{"claude", "11112222-3333-4444-5555-666677778888.jsonl", claudeFixture},
		{"codex", "2026/10/15/rollout-2026-10-15T11-41-45-22223333-4444-5555-6666-777788889999.jsonl", codexFixture},
	} {
		t.Run(tc.id, func(t *testing.T) {
			db, st := indexSpec(t, tc.id, writeFixture(t, t.TempDir(), tc.name, tc.fixture))
			if st.BadLines != 0 && tc.id != "pi" {
				t.Fatalf("坏行数 = %d（只有 pi 的语料里有一条故意的坏行）", st.BadLines)
			}
			got := dump(t, db)
			path := filepath.Join("testdata", tc.id+".golden.json")
			if update {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				buf, _ := json.MarshalIndent(got, "", "  ")
				if err := os.WriteFile(path, append(buf, '\n'), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%s: %v（先 UPDATE_GOLDEN=1 go test ./adapters/sources 生成）", path, err)
			}
			var want []string
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("与 golden 不一致\ngot:\n%s\n\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// TestIncremental 增量语义：二次运行只读新增字节，追加一轮只解析新行。
func TestIncremental(t *testing.T) {
	spec, ok := Get("pi")
	if !ok {
		t.Fatal("缺 pi.yaml")
	}
	dir := t.TempDir()
	p := writeFixture(t, dir, "2026-09-01T00-00-00-000Z_01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl", piFixture)
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(store.Source{ID: spec.ID, Kind: "jsonl", Root: dir}); err != nil {
		t.Fatal(err)
	}
	var c Cursor
	st, err := (Adapter{Spec: spec, Root: dir}).Index(db, &c)
	if err != nil {
		t.Fatal(err)
	}
	first := st.Events
	if first == 0 {
		t.Fatal("首次索引没有事件")
	}

	st2, err := (Adapter{Spec: spec, Root: dir}).Index(db, &c)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Skipped != 1 || st2.Events != 0 || st2.BytesRead != 0 {
		t.Fatalf("二次运行应全部跳过: skipped=%d events=%d read=%d", st2.Skipped, st2.Events, st2.BytesRead)
	}

	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"message","timestamp":1789000020000,"message":{"role":"user","content":[{"type":"text","text":"追加的一轮"}]}}` + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	st3, err := (Adapter{Spec: spec, Root: dir}).Index(db, &c)
	if err != nil {
		t.Fatal(err)
	}
	if st3.Events != 1 || st3.Skipped != 0 {
		t.Fatalf("追加一轮应只新增 1 条: events=%d skipped=%d", st3.Events, st3.Skipped)
	}
	var turns int
	if err := db.R().QueryRow(`SELECT turn_count FROM sessions WHERE id='01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee'`).Scan(&turns); err != nil {
		t.Fatal(err)
	}
	if turns != 3 {
		t.Fatalf("turn_count = %d, 期望 3", turns)
	}
}

// TestOnlyYAML 新增一个源只需要一份 yaml：这里造一种谁都没内置的「假格式」。
func TestOnlyYAML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)
	t.Setenv("MNEMO_TEST_FAKE_ROOT", t.TempDir())
	yaml := `id: fake
label: 假 harness
kind: jsonl
root: /nonexistent
env: MNEMO_TEST_FAKE_ROOT
suffix: .ndjson
session:
  require: {kind: header}
  id: [meta.chat_id]
  cwd: [meta.workdir]
  started_at: [meta.at]
ts: [at]
key: [kind]
cases:
  header: {emit: {role: user, kind: turn, text: [meta.seed]}, turn: true}
  turn:
    from: blocks
    parts:
      say: {role: assistant, kind: turn, text: [body]}
      run: {role: assistant, kind: tool_call, text: [payload], tool: [tool], args: [payload], json: true}
`
	writeFixture(t, filepath.Join(home, "sources"), "fake.yaml", yaml)
	resetCache()
	defer resetCache()

	spec, ok := Get("fake")
	if !ok {
		t.Fatalf("yaml 没有被加载: %v", LoadErrors())
	}
	if spec.Suffix != ".ndjson" || spec.Harness != "fake" {
		t.Fatalf("默认值没补上: %+v", spec)
	}
	fixture := `{"kind":"header","meta":{"chat_id":"chat-1","workdir":"/w","at":1789000000000,"seed":"开个新会话"}}
{"kind":"turn","at":1789000001000,"blocks":[{"type":"thinking","body":"不落库"},{"type":"say","body":"好的"},{"type":"run","tool":"bash","payload":{"cmd":"ls","n":1}}]}
`
	db, st := indexSpec(t, "fake", writeFixture(t, t.TempDir(), "chat-1.ndjson", fixture))
	if st.Events != 3 {
		t.Fatalf("事件数 = %d, 期望 3:\n%s", st.Events, strings.Join(dump(t, db), "\n"))
	}
	rows := dump(t, db)
	joined := strings.Join(rows, "\n")
	for _, want := range []string{
		// project 归一成目录名（B0），cwd 保留原值 —— 两者本来就是不同的东西
		"|fake|fake|w|/w|",
		"|assistant|turn|好的|",
		`|assistant|tool_call|{"cmd":"ls","n":1}|bash||`,
		"|user|turn|开个新会话|",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺 %q\n%s", want, joined)
		}
	}
}

// TestLoadErrors 坏 yaml 必须被报出来（而不是静默少一个源）。
func TestLoadErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)
	writeFixture(t, filepath.Join(home, "sources"), "broken.yaml", "id: broken\ncases: [\n")
	writeFixture(t, filepath.Join(home, "sources"), "incomplete.yaml", "id: incomplete\n")
	resetCache()
	defer resetCache()

	All()
	errs := LoadErrors()
	if len(errs) != 2 {
		t.Fatalf("应报 2 个问题，实际 %d: %v", len(errs), errs)
	}
	var sawBroken, sawIncomplete bool
	for _, e := range errs {
		msg := e.Error()
		sawBroken = sawBroken || strings.Contains(msg, "broken.yaml")
		sawIncomplete = sawIncomplete || strings.Contains(msg, "incomplete.yaml")
	}
	if !sawBroken || !sawIncomplete {
		t.Fatalf("报错没指到具体文件: %v", errs)
	}
	if _, ok := Get("broken"); ok {
		t.Fatal("坏的 yaml 不该被当成可用源")
	}
}

// TestBuiltinSpecs 内置声明的基本形状（root 展开、case 齐全）。
func TestBuiltinSpecs(t *testing.T) {
	for _, id := range []string{"pi", "claude", "codex"} {
		s, ok := Get(id)
		if !ok {
			t.Fatalf("缺内置源 %s", id)
		}
		if s.RootDir() == "" || !strings.HasPrefix(s.RootDir(), "/") {
			t.Fatalf("%s 的根目录没展开: %q", id, s.RootDir())
		}
		if s.Env == "" {
			t.Fatalf("%s 没声明可覆盖的环境变量", id)
		}
	}
}

// TestTimestampParse 时间兼容三种写法：RFC3339 字符串 / unix 毫秒 / unix 秒。
func TestTimestampParse(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want int64
	}{
		{"2026-09-01T00:00:00Z", 1788220800000},
		{float64(1789000000000), 1789000000000},
		{float64(1789000000), 1789000000000},
		{"1789000000", 1789000000000},
		{"", 0},
		{"看不懂的格式", 0},
		{nil, 0},
	} {
		if got := parseTS(tc.in); got != tc.want {
			t.Fatalf("parseTS(%v) = %d, 期望 %d", tc.in, got, tc.want)
		}
	}
}

// TestToolCallArgsNotTruncated 工具入参不在解析层截断（满篇参数就是「答案本体」）：
// store 负责「内联 2KB 进 FTS + 全文外置」，所以这里断言内联 ≤ InlineMax 且全文可读回。
func TestToolCallArgsNotTruncated(t *testing.T) {
	content := strings.Repeat("这是要写入文件的内容。", 350)
	args, err := json.Marshal(map[string]any{"file_path": "/tmp/x.md", "content": content})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	body := `{"type":"session","version":"1","id":"01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","timestamp":1789000000000,"cwd":"/tmp/proj"}` + "\n" +
		`{"type":"message","timestamp":1789000001000,"message":{"role":"assistant","content":[{"type":"toolCall","name":"write","arguments":` + string(args) + `}]}}` + "\n"
	db, st := indexSpec(t, "pi", writeFixture(t, dir, "s.jsonl", body))
	// 样本 JSONL 是合法的：坏行数必须为 0（原先 indexSpec 的 Stats 被 `_` 丢掉，索引崩/全判坏也看不出来）
	// （2026-12-31 审查 · class=test-assertion-weak）。
	if st.BadLines != 0 {
		t.Fatalf("合法样本不该有坏行，实际 %d（stats=%+v）", st.BadLines, st)
	}
	if st.Events == 0 {
		t.Fatalf("样本应索引出事件（stats=%+v）", st)
	}

	var evID int64
	var inlineLen int
	if err := db.R().QueryRow(`SELECT id, length(CAST(text AS BLOB)) FROM events WHERE kind='tool_call'`).Scan(&evID, &inlineLen); err != nil {
		t.Fatal(err)
	}
	if inlineLen > store.InlineMax {
		t.Fatalf("内联 %d 字节超过上限 %d", inlineLen, store.InlineMax)
	}
	full, err := db.BlobText(evID)
	if err != nil {
		t.Fatalf("入参全文应外置可读回: %v", err)
	}
	if len(full) <= store.InlineMax {
		t.Fatalf("外置全文只有 %d 字节，参数被解析层截断了", len(full))
	}
	if !strings.Contains(full, content) {
		t.Fatal("外置全文里找不到完整内容")
	}
}

// TestEmptyAndThinkingDropped 空文本 / thinking / 缺入参的工具调用都不落库
// （空文本事件的 hash 全局唯一，会跨会话去重串号）。
func TestEmptyAndThinkingDropped(t *testing.T) {
	body := `{"type":"session","id":"01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","timestamp":1789000000000,"cwd":"/tmp/p"}` + "\n" +
		`{"type":"message","timestamp":1789000001000,"message":{"role":"user","content":[{"type":"text","text":"   "}]}}` + "\n" +
		`{"type":"message","timestamp":1789000002000,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"推测"},{"type":"toolCall","name":"bash"}]}}` + "\n" +
		`{"type":"message","timestamp":1789000003000,"message":{"role":"toolResult","toolName":"bash","content":[{"type":"text","text":""}]}}` + "\n"
	db, st := indexSpec(t, "pi", writeFixture(t, t.TempDir(), "s.jsonl", body))
	if st.Events != 0 {
		t.Fatalf("不该有任何事件，实际 %d:\n%s", st.Events, strings.Join(dump(t, db), "\n"))
	}
}

// FuzzDecode 逐行解码是处理不可信输入的地方（半行、乱码、6MB 大行）。
// 只断言「不 panic + 不产生空文本事件」；内容正确性由 golden 负责。
func FuzzDecode(f *testing.F) {
	for _, seed := range []string{
		`{"type":"message","timestamp":1789000001000,"message":{"role":"user","content":[{"type":"text","text":"沙箱"}]}}`,
		`{"type":"message","timestamp":"2026-09-01T00:00:00Z","message":{"role":"assistant","content":[{"type":"toolCall","name":"bash","arguments":{"command":"ls"}}]}}`,
		`{"type":"user","sessionId":"s","message":{"role":"user","content":[{"type":"text","text":"你好"}]}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{}"}}`,
		`{"type":"session"`,
		``,
	} {
		f.Add([]byte(seed))
	}
	specs := []Spec{mustSpec(f, "pi"), mustSpec(f, "claude"), mustSpec(f, "codex")}
	f.Fuzz(func(t *testing.T, line []byte) {
		if len(line) > 1<<20 { // 大行不该让解码器吃到不可控内存
			return
		}
		for _, s := range specs {
			var turn int
			rows, _, eligible, bad := s.decodeLine(line, "sid", &turn)
			// 诊断返回值不能丢：判 bad 时既不该出 rows 也不该声称 eligible；
			// 否则解码器把整行一律判 bad + 不出 rows，下面的断言就恒真。
			if bad {
				if len(rows) != 0 || eligible {
					t.Fatalf("%s 判 bad 却仍 eligible=%v / 出了 %d 行（输入 %q）", s.ID, eligible, len(rows), line)
				}
				continue
			}
			if len(rows) != 0 && !eligible {
				t.Fatalf("%s 出了 %d 行却声称不 eligible（输入 %q）", s.ID, len(rows), line)
			}
			for _, e := range rows {
				if strings.TrimSpace(e.Text) == "" {
					t.Fatalf("%s 解码出空文本事件: %+v（输入 %q）", s.ID, e, line)
				}
				if e.Role == "" || e.Kind == "" || e.TurnIdx < 0 {
					t.Fatalf("%s 事件字段不合法: %+v", s.ID, e)
				}
			}
		}
	})
}

func mustSpec(tb testing.TB, id string) Spec {
	tb.Helper()
	s, ok := Get(id)
	if !ok {
		tb.Fatalf("缺内置声明 %s", id)
	}
	return s
}

// TestCursorPruneStaleFiles 源的文件被删/归档后，游标不能留一条永远好不了的记录
// （否则 doctor 会一直报"游标里有 N 个文件已不存在"，告警疲劳的起点）。
// 只清游标，**不动库里的事件** —— 文件没了不等于历史该忘（那是 forget 的事）。
func TestCursorPruneStaleFiles(t *testing.T) {
	spec, ok := Get("pi")
	if !ok {
		t.Fatal("缺 pi.yaml")
	}
	dir := t.TempDir()
	keepName := "2026-09-01T00-00-00-000Z_01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl"
	goneName := "2026-09-02T00-00-00-000Z_01bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl"
	keep := writeFixture(t, dir, keepName, piFixture)
	// 删掉的那份要有自己的会话 id 与独有正文（同一段文本会被全局 hash 去重）
	gone := writeFixture(t, dir, goneName, `{"type":"session","id":"01bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee","timestamp":1789000100000,"cwd":"/tmp/gone"}
{"type":"message","timestamp":1789000101000,"message":{"role":"user","content":[{"type":"text","text":"只存在于即将被删除的文件里的内容"}]}}`)

	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(store.Source{ID: spec.ID, Kind: "jsonl", Root: dir}); err != nil {
		t.Fatal(err)
	}
	var c Cursor
	if _, err := (Adapter{Spec: spec, Root: dir}).Index(db, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Files) != 2 {
		t.Fatalf("游标应有 2 个文件，实际 %d", len(c.Files))
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	st, err := (Adapter{Spec: spec, Root: dir}).Index(db, &c)
	if err != nil {
		t.Fatal(err)
	}
	if st.Pruned != 1 {
		t.Fatalf("应清理 1 条游标，实际 %d", st.Pruned)
	}
	if _, ok := c.Files[gone]; ok {
		t.Fatal("已不存在的文件不该留在游标里")
	}
	if _, ok := c.Files[keep]; !ok {
		t.Fatal("还在的文件被误清掉了")
	}

	// 再跑一次：没有可清的了（幂等），也不该把跳过状态搞乱
	st2, err := (Adapter{Spec: spec, Root: dir}).Index(db, &c)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Pruned != 0 || st2.Skipped != 1 || st2.BytesRead != 0 {
		t.Fatalf("二次运行应 0 清理/全跳过/0 字节: pruned=%d skipped=%d read=%d",
			st2.Pruned, st2.Skipped, st2.BytesRead)
	}
	// 事件保留（不静默丢历史）
	var evs int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE session_id LIKE '01bbbbbbbb%'`).Scan(&evs); err != nil {
		t.Fatal(err)
	}
	if evs == 0 {
		t.Fatal("文件消失不该删掉库里已索引的事件")
	}
}

// ---- 压缩摘要（v26）：pi compaction / claude isCompactSummary / codex compacted 同一 kind:summary ----
//
// 夹具取本机真实形状：
//   - pi：{"type":"compaction", "id","parentId","timestamp","summary"}（无 message.role）；
//   - claude：/compact 后的 user 行带 isCompactSummary:true（type 仍是 user）；
//     type:summary 行是 /resume 标题摘要，**必须零入库**（防标题噪声）；
//   - codex：CompactedItemWire → {"type":"compacted","payload":{"message":…}}（replacement_history 不采）。
const piCompactionFixture = `{"type":"session","version":"3","id":"01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","timestamp":1789000000000,"cwd":"/tmp/proj"}
{"type":"message","timestamp":1789000001000,"message":{"role":"user","content":[{"type":"text","text":"第一轮提问"}]}}
{"type":"compaction","id":"80e68496","parentId":"9573c6c0","timestamp":"2026-12-13T08:13:53.271Z","summary":"## Goal\n继续开发 mnemo 的摘要入库（kind:summary）"}
{"type":"compaction","id":"c989345a","parentId":"1bdd2323","timestamp":"2026-12-14T08:13:53.271Z","summary":"## Goal\n第二份压缩摘要"}
`

const claudeSummaryFixture = `{"parentUuid":null,"cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","version":"2.1.1","type":"user","message":{"role":"user","content":"第一轮提问"},"uuid":"u1","timestamp":"2026-01-08T07:18:02.948Z"}
{"cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"summary","summary":"会话标题摘要（/resume 用，不入库）","timestamp":"2026-01-08T07:18:10.000Z"}
{"parentUuid":"u1","isCompactSummary":true,"cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"user","message":{"role":"user","content":"This session is being continued from a previous conversation. 压缩摘要正文"},"uuid":"u9","timestamp":"2026-01-08T07:18:20.000Z"}
{"parentUuid":"u9","cwd":"/Users/x/proj","sessionId":"11112222-3333-4444-5555-666677778888","type":"user","message":{"role":"user","content":"压缩后的下一轮提问"},"uuid":"u10","timestamp":"2026-01-08T07:18:30.000Z"}
`

const codexCompactedFixture = `{"timestamp":"2026-10-15T11:41:45.000Z","type":"session_meta","payload":{"session_id":"22223333-4444-5555-6666-777788889999","id":"22223333-4444-5555-6666-777788889999","timestamp":"2026-10-15T11:41:45.000Z","cwd":"/work/api","originator":"codex_cli_rs"}}
{"timestamp":"2026-10-15T11:41:47.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"把迁移脚本改成幂等"}]}}
{"timestamp":"2026-10-15T11:41:55.000Z","type":"compacted","payload":{"message":"压缩摘要：迁移脚本已改完，剩余收尾项两项","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":"更大的历史正文，不采"}]}]}}
{"timestamp":"2026-10-15T11:41:56.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"压缩后继续"}]}}
`

// TestSummaryEvents 三套夹具各断言 ≥1 条 kind:summary，且摘要不 ++turn、claude type:summary 零入库。
func TestSummaryEvents(t *testing.T) {
	cases := []struct {
		id        string
		file      string
		fixture   string
		wantText  string // 必须命中的摘要正文前缀
		wantN     int    // kind=summary 事件条数
		wantTurns int    // 会话 turns（摘要不 ++turn）
	}{
		{"pi", "2026-12-13T08-13-53-271Z_01aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl", piCompactionFixture, "## Goal\n继续开发 mnemo 的摘要入库（kind:summary）", 2, 1},
		{"claude", "11112222-3333-4444-5555-666677778888.jsonl", claudeSummaryFixture, "This session is being continued", 1, 2},
		{"codex", "2026/10/15/rollout-2026-10-15T11-41-45-22223333-4444-5555-6666-777788889999.jsonl", codexCompactedFixture, "压缩摘要：迁移脚本已改完", 1, 2},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			db, st := indexSpec(t, tc.id, writeFixture(t, t.TempDir(), tc.file, tc.fixture))
			if st.BadLines != 0 {
				t.Fatalf("合法样本不该有坏行，实际 %d", st.BadLines)
			}
			rows, err := db.R().Query(`SELECT text, role, kind FROM events WHERE kind='summary' ORDER BY id`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var n int
			var joined string
			for rows.Next() {
				var text, role, kind string
				if err := rows.Scan(&text, &role, &kind); err != nil {
					t.Fatal(err)
				}
				n++
				joined += text + "\n"
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if n != tc.wantN {
				t.Fatalf("kind=summary 事件数 = %d，期望 %d", n, tc.wantN)
			}
			if !strings.Contains(joined, tc.wantText) {
				t.Fatalf("摘要正文里找不到 %q：%q", tc.wantText, joined)
			}
			// 摘要不能 --turn（turn 数只数真人/正文轮次）
			var turns int
			if err := db.R().QueryRow(`SELECT MAX(turn_count) FROM sessions`).Scan(&turns); err != nil {
				t.Fatal(err)
			}
			if turns != tc.wantTurns {
				t.Fatalf("turn_count = %d，期望 %d（摘要不 ++turn）", turns, tc.wantTurns)
			}
		})
	}
}

// TestClaudeTitleSummaryDropped type:summary 行（/resume 标题摘要）必须零入库。
func TestClaudeTitleSummaryDropped(t *testing.T) {
	db, _ := indexSpec(t, "claude", writeFixture(t, t.TempDir(),
		"11112222-3333-4444-5555-666677778888.jsonl", claudeSummaryFixture))
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE text LIKE '%会话标题摘要%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("type:summary 标题摘要行被入库了 %d 条（应 0）", n)
	}
}

// TestRequireBoolNormalized 布尔归一化：session.require 与 case 级 require 都要让 JSON true 对上 "true"。
func TestRequireBoolNormalized(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)
	t.Setenv("MNEMO_TEST_BOOL_ROOT", t.TempDir())
	yaml := `id: boolreq
label: 布尔 require
kind: jsonl
root: /nonexistent
env: MNEMO_TEST_BOOL_ROOT
suffix: .jsonl
session:
  require: {meta.ok: "true"}
  id: [meta.chat_id]
  cwd: [meta.workdir]
ts: [at]
key: [kind]
require_cases:
  - require: {flag: "true"}
    emit: {role: system, kind: summary, text: [body]}
cases:
  say: {emit: {role: user, kind: turn, text: [body]}, turn: true}
`
	writeFixture(t, filepath.Join(home, "sources"), "boolreq.yaml", yaml)
	resetCache()
	defer resetCache()
	if _, ok := Get("boolreq"); !ok {
		t.Fatalf("yaml 未加载: %v", LoadErrors())
	}
	fixture := `{"kind":"header","meta":{"ok":true,"chat_id":"chat-bool","workdir":"/w"}}
{"kind":"say","flag":true,"at":1789000001000,"body":"摘要正文"}
{"kind":"say","at":1789000002000,"body":"普通提问"}
`
	db, _ := indexSpec(t, "boolreq", writeFixture(t, t.TempDir(), "chat-bool.jsonl", fixture))
	var id, proj string
	if err := db.R().QueryRow(`SELECT id, project FROM sessions`).Scan(&id, &proj); err != nil {
		t.Fatal(err)
	}
	if id != "chat-bool" || proj != "w" {
		t.Fatalf("session.require 布尔归一化失效：id=%q project=%q", id, proj)
	}
	var summaryN, turnN int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE kind='summary'`).Scan(&summaryN); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE kind='turn'`).Scan(&turnN); err != nil {
		t.Fatal(err)
	}
	if summaryN != 1 || turnN != 1 {
		t.Fatalf("case 级 require 布尔归一化失效：summary=%d turn=%d", summaryN, turnN)
	}
}

// ---- dsh（DeepSeek Harness）：zstd 事件溯源 jsonl（P4 / v26）----
//
// 夹具 = 本机真实 session.v2.jsonl.zstd 截段（2026-12-31，session-a1e788ed…）：
// 首行 session 头 + 真人 user/message（source.kind=user）+ runtime-context 快照
// （source.kind=plugin，每轮一条，**必须零入库**）+ assistant/message。
// compaction/summary 行按 dsh 核心内置压缩事件的形状构造（本机会话尚无压缩记录）：
// {"type":"compaction/summary","seq":N,"time":<ms>,"data":{"summary":…,"shadowedSeqs":[…]}}。
var dshFixtureReal = []string{
	`{"type":"session","version":2,"id":"session-a1e788ed-66ff-4021-ad3b-1f06d49fc2a1","createdAt":1787785225944,"cwd":"/Users/nekoleamo/Downloads","isSeeded":false,"delegationDepth":0,"agentPreset":"standard"}`,
	`{"type":"session/end-seed","seq":3,"time":1788027663992,"data":{}}`,
	`{"type":"turn/start","seq":5,"time":1788662776647,"data":{"turn":1}}`,
	`{"type":"user/message","seq":8,"time":1788662776670,"data":{"content":[{"type":"text","text":"你好"}],"source":{"kind":"user","rpcId":"0b260158-cd5c-4ff4-8e51-39879c4faa4d","clientTimeZone":"Asia/Shanghai"},"role":"user","id":"666e14d5-d0e8-44ab-83cc-cbeef1fb57df"},"surfaceOp":"append"}`,
	`{"type":"user/message","seq":9,"time":1788662776672,"data":{"content":[{"type":"text","text":"Current runtime context. This snapshot supersedes earlier runtime-context snapshots.\n\nCurrent DSH file policy: workspace-write."}],"source":{"kind":"plugin","plugin":"@deepseek-ai/dsh-system-prompt","form":"snapshot"},"role":"user","id":"aaaa1111-0000-0000-0000-000000000000"},"surfaceOp":"append"}`,
	`{"type":"assistant/message","seq":15,"time":1788662777264,"data":{"turn":1,"step":1,"message":{"role":"assistant","content":[{"type":"text","text":"你好！有什么我可以帮你的吗？"}],"source":{"kind":"model","provider":"deepseek-official","model":"deepseek-v4-flash"},"id":"34533559-139a-4edc-9b42-979e3e9c9a3a"},"usage":{"inputTokens":8074,"outputTokens":9,"totalTokens":8083}}}`,
	// 构造行：核心内置压缩事件（summary + shadowedSeqs），形状按 compaction/summary 的持久化契约。
	`{"type":"compaction/summary","seq":16,"time":1788662790000,"data":{"summary":"压缩摘要：本会话完成了构建脚本的增量索引改造。","shadowedSeqs":[8,9,15]}}`,
}

func writeZstdFixture(t *testing.T, dir, name string, lines []string) string {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write([]byte(strings.Join(lines, "\n") + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestDshAdapter dsh：zstd 解压 → 三类事件；plugin 快照零入库；摘要 kind=summary 不 ++turn。
func TestDshAdapter(t *testing.T) {
	dir := t.TempDir()
	writeZstdFixture(t, dir, "session-a1e788ed-66ff-4021-ad3b-1f06d49fc2a1/session.v2.jsonl.zstd", dshFixtureReal)
	db, st := indexSpec(t, "dsh", dir)
	if st.BadLines != 0 {
		t.Fatalf("合法样本不该有坏行，实际 %d", st.BadLines)
	}
	if st.Events != 3 {
		t.Fatalf("事件数 = %d，期望 3（user + assistant + summary；plugin 快照不落库）:\n%s",
			st.Events, strings.Join(dump(t, db), "\n"))
	}
	var sid, harness, cwd string
	var created int64
	if err := db.R().QueryRow(`SELECT id, harness, COALESCE(cwd,''), started_at FROM sessions`).Scan(&sid, &harness, &cwd, &created); err != nil {
		t.Fatal(err)
	}
	if sid != "session-a1e788ed-66ff-4021-ad3b-1f06d49fc2a1" || harness != "dsh" || cwd != "/Users/nekoleamo/Downloads" || created != 1787785225944 {
		t.Fatalf("会话头解析不对: id=%q harness=%q cwd=%q started_at=%d", sid, harness, cwd, created)
	}
	var summaryN int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE kind='summary' AND text LIKE '%压缩摘要%'`).Scan(&summaryN); err != nil {
		t.Fatal(err)
	}
	if summaryN != 1 {
		t.Fatalf("compaction/summary 应产出 1 条 kind=summary，实际 %d", summaryN)
	}
	var pluginN int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events WHERE text LIKE '%Current runtime context%'`).Scan(&pluginN); err != nil {
		t.Fatal(err)
	}
	if pluginN != 0 {
		t.Fatalf("runtime-context 快照（source.kind=plugin）被入库了 %d 条（应 0）", pluginN)
	}
	var turns int
	if err := db.R().QueryRow(`SELECT turn_count FROM sessions WHERE id = ?1`, sid).Scan(&turns); err != nil {
		t.Fatal(err)
	}
	if turns != 1 {
		t.Fatalf("turn_count = %d，期望 1（只有真人 user/message ++turn，摘要不 ++turn）", turns)
	}
	var ts int64
	if err := db.R().QueryRow(`SELECT ts FROM events WHERE role='user'`).Scan(&ts); err != nil {
		t.Fatal(err)
	}
	if ts != 1788662776670 {
		t.Fatalf("user 事件 ts = %d，期望 epoch ms 1788662776670", ts)
	}
}

// TestDshIncrementalRedo 文件变了就整份重读（zstd 流不能按偏移续读），重复事件按 hash 去重幂等。
func TestDshIncrementalRedo(t *testing.T) {
	dir := t.TempDir()
	name := "session-a1e788ed-66ff-4021-ad3b-1f06d49fc2a1/session.v2.jsonl.zstd"
	writeZstdFixture(t, dir, name, dshFixtureReal)
	spec, ok := Get("dsh")
	if !ok {
		t.Fatal("缺 dsh.yaml")
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(store.Source{ID: spec.ID, Kind: "jsonl", Root: dir}); err != nil {
		t.Fatal(err)
	}
	var cur Cursor
	st1, err := (Adapter{Spec: spec, Root: dir}).Index(db, &cur)
	if err != nil {
		t.Fatal(err)
	}
	if st1.Events != 3 {
		t.Fatalf("首次索引事件数 = %d，期望 3", st1.Events)
	}
	// 文件追加一行 → 整份重读、只新增这一条（其余 hash 去重）
	writeZstdFixture(t, dir, name, append(append([]string{}, dshFixtureReal...),
		`{"type":"user/message","seq":17,"time":1788662800000,"data":{"content":[{"type":"text","text":"追加的一轮"}],"source":{"kind":"user"},"role":"user"}}`))
	st2, err := (Adapter{Spec: spec, Root: dir}).Index(db, &cur)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Events != 1 {
		t.Fatalf("重读后新增事件数 = %d，期望 1（重复事件按 hash 去重）", st2.Events)
	}
	st3, err := (Adapter{Spec: spec, Root: dir}).Index(db, &cur)
	if err != nil {
		t.Fatal(err)
	}
	if st3.Skipped != 1 || st3.Events != 0 {
		t.Fatalf("二次索引应跳过: skipped=%d events=%d", st3.Skipped, st3.Events)
	}
}

// TestDshBadFileSkipped 单个坏 zstd 文件不能中断整源索引：跳过它（游标不动、
// 计入 BadFiles/BadPaths），继续索引后面的好文件；下一轮坏文件重试但仍不挡路。
func TestDshBadFileSkipped(t *testing.T) {
	dir := t.TempDir()
	name1 := "session-11111111-1111-1111-1111-111111111111/session.v2.jsonl.zstd"
	nameBad := "session-22222222-2222-2222-2222-222222222222/session.v2.jsonl.zstd"
	name2 := "session-33333333-3333-3333-3333-333333333333/session.v2.jsonl.zstd"
	p1 := writeZstdFixture(t, dir, name1, dshFixtureReal)
	good2 := make([]string, len(dshFixtureReal))
	for i, l := range dshFixtureReal {
		l = strings.ReplaceAll(l, "session-a1e788ed-66ff-4021-ad3b-1f06d49fc2a1", "session-33333333-3333-3333-3333-333333333333")
		good2[i] = strings.ReplaceAll(l, "你好", "第二份会话提问")
	}
	p2 := writeZstdFixture(t, dir, name2, good2)
	pBad := filepath.Join(dir, nameBad)
	if err := os.MkdirAll(filepath.Dir(pBad), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pBad, []byte("not a zstd stream"), 0o644); err != nil {
		t.Fatal(err)
	}

	spec, ok := Get("dsh")
	if !ok {
		t.Fatal("缺 dsh.yaml")
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(store.Source{ID: spec.ID, Kind: "jsonl", Root: dir}); err != nil {
		t.Fatal(err)
	}
	var cur Cursor
	st, err := (Adapter{Spec: spec, Root: dir}).Index(db, &cur)
	if err != nil {
		t.Fatalf("坏文件不该让 Index 返回错误: %v", err)
	}
	if st.BadFiles != 1 || len(st.BadPaths) != 1 || !strings.Contains(st.BadPaths[0], pBad) {
		t.Fatalf("坏文件应计入 BadFiles/BadPaths: bad=%d paths=%v", st.BadFiles, st.BadPaths)
	}
	if st.Sessions != 2 || st.Events != 6 {
		t.Fatalf("坏文件后面的好文件也要索引: sessions=%d events=%d", st.Sessions, st.Events)
	}
	if _, ok := cur.Files[pBad]; ok {
		t.Fatalf("坏文件游标不该推进: %+v", cur.Files[pBad])
	}
	if _, ok := cur.Files[p1]; !ok {
		t.Fatalf("好文件 1 缺游标: %v", cur.Files)
	}
	if _, ok := cur.Files[p2]; !ok {
		t.Fatalf("坏文件之后的好文件 2 缺游标: %v", cur.Files)
	}

	st2, err := (Adapter{Spec: spec, Root: dir}).Index(db, &cur)
	if err != nil {
		t.Fatalf("二次索引不该报错: %v", err)
	}
	if st2.BadFiles != 1 || st2.Skipped != 2 || st2.Events != 0 {
		t.Fatalf("二次索引: bad=%d skipped=%d events=%d", st2.BadFiles, st2.Skipped, st2.Events)
	}
}

// TestStreamZstdGuards 解压守卫负例：单行超 MaxLine / 解压总字节超上限都要报错
// （被 Index 降级成文件级 bad，不影响其余文件）。
func TestStreamZstdGuards(t *testing.T) {
	if _, _, err := readLineBounded(bufio.NewReaderSize(strings.NewReader("1234567890\n"), 4), 5); err == nil ||
		!strings.Contains(err.Error(), "单行超过") {
		t.Fatalf("单行超限应报错，得到 %v", err)
	}
	dir := t.TempDir()
	p := writeZstdFixture(t, dir, "g/session.v2.jsonl.zstd", []string{`{"a":1}`})
	if _, _, err := streamZstdLimit(p, func([]byte) error { return nil }, 3); err == nil ||
		!strings.Contains(err.Error(), "解压后超过") {
		t.Fatalf("解压总字节超限应报错，得到 %v", err)
	}
	if _, _, err := streamZstdLimit(p, func([]byte) error { return nil }, 1<<20); err != nil {
		t.Fatalf("预算内不该报错: %v", err)
	}
}
