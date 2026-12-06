package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestFeedbackGapsClassify D3 零命中自愈：分类必须是"能在库里验证的事实"，不是猜。
//
// 判据（2026-12-01）：
//   - 实词**大部分**在该会话里 → lex（说法/词序问题，先试换说法）
//   - 只碰到泛词（< 一半） → new（库里真没有，该补语料）
//
// 这条分类错了，"待补清单"就会把该补语料的活儿写成"换个说法"，等于白干。
func TestFeedbackGapsClassify(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	sid := "01gap0001-0000-0000-0000-000000000000"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title)
		VALUES (?1,'pi','pi','mnemo',1700000000000,'沙箱排查')`, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: sid, TurnIdx: 1, TS: 1700000000000, Role: "assistant", Kind: "turn",
			Text: "沙箱构建失败是因为导出符号缺失，改 tools/sandbox.sh 就好。"},
	}); err != nil {
		t.Fatal(err)
	}
	log := func(q string, n int) {
		if err := db.LogQuery(store.QueryLogRow{Mode: "recall", Q: q, Project: "mnemo", ResultN: 0, Bytes: 0}); err != nil {
			t.Fatal(err)
		}
		_ = n
	}
	log("沙箱构建失败导出符号缺失", 1)
	log("Photoshop 图层蒙版怎么用", 1)

	out, err := runCLI(t, "feedback", "gaps", "--db", dbPath, "--days", "3650", "--json")
	if err != nil {
		t.Fatalf("feedback gaps: %v\n%s", err, out)
	}
	var items []GapItem
	if err := json.Unmarshal([]byte(out), &items); err != nil {
		t.Fatalf("JSON 解析失败: %v\n%s", err, out)
	}
	if len(items) != 2 {
		t.Fatalf("应列出 2 条零命中，得到 %d 条", len(items))
	}
	byQ := map[string]GapItem{}
	for _, it := range items {
		byQ[it.Query] = it
	}
	lex := byQ["沙箱构建失败导出符号缺失"]
	if lex.Class != "lex" || lex.Nearest == "" || lex.TermsHit*2 < lex.TermsTotal {
		t.Fatalf("词都在库里的应判 lex 且带最接近会话: %+v", lex)
	}
	fresh := byQ["Photoshop 图层蒙版怎么用"]
	if fresh.Class != "new" || fresh.TermsHit*2 >= fresh.TermsTotal {
		t.Fatalf("库里没有的应判 new: %+v", fresh)
	}

	// --accept 落成 pending 待办（人确认后才进召回）
	out, err = runCLI(t, "feedback", "gaps", "--db", dbPath, "--days", "3650", "--accept", "1")
	if err != nil {
		t.Fatalf("--accept: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已记下 #") || !strings.Contains(out, "pending") {
		t.Fatalf("--accept 应报出笔记 id 与 pending 状态:\n%s", out)
	}
	var noteLen int
	var state string
	if err := db.R().QueryRow(`SELECT length(text), state FROM notes WHERE kind='todo' ORDER BY id DESC LIMIT 1`).
		Scan(&noteLen, &state); err != nil {
		t.Fatalf("待办没写进库: %v", err)
	}
	if state != "pending" || noteLen < 10 {
		t.Fatalf("待办应是 pending 且自包含，得到 state=%q len=%d", state, noteLen)
	}
}

// TestFeedbackGapsShapeAndEntrance 零命中清单必须先分「谁在问、问的是什么」。
//
// 两条真库事实（2026-12-06 实测）：
//   - 近 14 天 109 行零命中**全是 mode=inject**（主动查询零命中是 0/64），
//     而 gaps 原来一条 mode 过滤都没有 → 整张"该换说法"清单其实是注入空块；
//   - 40 条里 6 条是 2044/1421/472 字的指令体或 JSON（wf review 把整段任务提示当查询），
//     它们永远零命中，算进"人问的零命中率"只会把结论带偏。
func TestFeedbackGapsShapeAndEntrance(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	logQ := func(q, mode string) {
		if err := db.LogQuery(store.QueryLogRow{Mode: mode, Q: q, Project: "mnemo", ResultN: 0}); err != nil {
			t.Fatal(err)
		}
	}
	logQ("沙箱构建失败导出符号缺失", "recall")
	logQ(strings.Repeat("取改动用：git diff 5c09dc54b4dd..HEAD -- ", 12), "recall") // >160 字 → 指令体
	logQ("提交并发布新版", "inject")

	items := func(args ...string) []GapItem {
		t.Helper()
		full := append([]string{"feedback", "gaps", "--db", dbPath, "--days", "3650", "--json"}, args...)
		out, err := runCLI(t, full...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", full, err, out)
		}
		var got []GapItem
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("JSON 解析失败: %v\n%s", err, out)
		}
		return got
	}

	// 默认：主动查询侧 + 排除指令体 → 只剩 1 条
	if got := items(); len(got) != 1 || got[0].Query != "沙箱构建失败导出符号缺失" || got[0].Shape != store.ShapeQuery {
		t.Fatalf("默认口径应只列人问的那一条（排除指令体与注入侧）: %+v", got)
	}
	// --include-prompts 把指令体带回来
	if got := items("--include-prompts"); len(got) != 2 {
		t.Fatalf("--include-prompts 应多出指令体一条: %d 条", len(got))
	}
	// --entrance inject 看注入侧空块
	inj := items("--entrance", "inject")
	if len(inj) != 1 || inj[0].Mode != "inject" || inj[0].Query != "提交并发布新版" {
		t.Fatalf("--entrance inject 应只列注入侧: %+v", inj)
	}
	// --entrance all 不分入口（形状过滤仍然生效：指令体要 --include-prompts 才带）
	if got := items("--entrance", "all"); len(got) != 2 {
		t.Fatalf("--entrance all 应列 2 条（指令体仍被排除）: %d 条", len(got))
	}
	if got := items("--entrance", "all", "--include-prompts"); len(got) != 3 {
		t.Fatalf("--entrance all --include-prompts 应列 3 条: %d 条", len(got))
	}
}

// TestFeedbackGapsReplayDistinguishesGate replay 必须能区分「闸门吃掉」与「库里没有」，
// 而且**不许写反馈日志**（它是诊断，不是一次真实查询）。
func TestFeedbackGapsReplayDistinguishesGate(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mnemo.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	sid := "01gap0002-0000-0000-0000-000000000000"
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title)
		VALUES (?1,'pi','pi','mnemo',1700000000000,'沙箱排查')`, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: sid, TurnIdx: 1, TS: 1700000000000, Role: "assistant", Kind: "turn",
			Text: "沙箱构建失败是因为导出符号缺失，改 tools/sandbox.sh 就好。"},
	}); err != nil {
		t.Fatal(err)
	}
	before := countRows(t, db, "query_log")
	// 两条零命中：一条库里确实有（应能重放出来）、一条库里没有
	for _, q := range []string{"沙箱构建失败导出符号缺失", "Photoshop 图层蒙版怎么用"} {
		if err := db.LogQuery(store.QueryLogRow{Mode: "recall", Q: q, Project: "mnemo", ResultN: 0}); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runCLI(t, "feedback", "gaps", "--db", dbPath, "--days", "3650", "--replay", "--json")
	if err != nil {
		t.Fatalf("--replay: %v\n%s", err, out)
	}
	var items []GapItem
	if err := json.Unmarshal([]byte(out), &items); err != nil {
		t.Fatalf("JSON 解析失败: %v\n%s", err, out)
	}
	byQ := map[string]GapItem{}
	for _, it := range items {
		byQ[it.Query] = it
	}
	if hit := byQ["沙箱构建失败导出符号缺失"]; hit.NowN < 1 || hit.Verdict == "" || hit.Verdict == "missing" {
		t.Fatalf("库里有的必须重放出来，且不能判 missing: %+v", hit)
	}
	if miss := byQ["Photoshop 图层蒙版怎么用"]; miss.NowN != 0 || miss.Verdict != "missing" {
		t.Fatalf("库里没有的应判 missing: %+v", miss)
	}
	if after := countRows(t, db, "query_log"); after != before+2 {
		t.Fatalf("replay 不许写库：只有先前那 2 条日志，实际 %d → %d", before, after)
	}
}

// countRows 数一张表的行数（replay 有没有偷偷写库，只能靠它证）。
func countRows(t *testing.T, db *store.DB, table string) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
