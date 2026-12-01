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
