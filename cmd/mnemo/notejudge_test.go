package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/modelcfg"
	"github.com/nekoleamo/mnemo/internal/store"
)

// judgeFixture 建三条笔记 + 两条 related 边（一条真相反、一条互补）。
func judgeFixture(t *testing.T) (dbPath string, src, opp, comp int64) {
	t.Helper()
	dbPath, _ = fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.MetaSet("tier", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := modelcfg.SetEnabled(db, "note-contradict", true); err != nil {
		t.Fatal(err)
	}
	mk := func(text string) int64 {
		t.Helper()
		id, err := db.AddNote(store.Note{Project: "p", Kind: "decision", Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	src = mk("构建命令固定用 pnpm build")
	opp = mk("构建命令不要用 pnpm build，改用 bun run build")
	comp = mk("pnpm build 之前要先跑 pnpm install 装依赖")
	if _, err := db.W().Exec(`INSERT INTO note_links(src,dst,kind,weight,built_at) VALUES
		(?1,?2,'related',0.75,1), (?1,?3,'related',0.65,1)`, src, opp, comp); err != nil {
		t.Fatal(err)
	}
	return dbPath, src, opp, comp
}

// TestNoteJudgeTwoPhase 两段式：导出待判对 → 回写判定（相反/不矛盾）→ 不再重问。
func TestNoteJudgeTwoPhase(t *testing.T) {
	dbPath, src, opp, comp := judgeFixture(t)
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "pairs.jsonl")
	out, err := runCLI(t, "note", "links", "--judge", "--export", exportPath, "--db", dbPath, "--limit", "10")
	if err != nil {
		t.Fatalf("--export: %v\n%s", err, out)
	}
	rows := readJSONL(t, exportPath)
	if len(rows) != 2 {
		t.Fatalf("应导出 2 对：%+v", rows)
	}
	payload, _ := rows[0]["payload"].(string)
	if !strings.Contains(payload, "contradicts") || !strings.Contains(payload, "同一件事") {
		t.Fatalf("payload 应是判定提示词：\n%s", payload)
	}
	// 第一条判相反、第二条判不矛盾
	resPath := filepath.Join(dir, "pairs.out.jsonl")
	writeJSONL(t, resPath, []map[string]any{
		{"id": rows[0]["id"], "out": `{"contradicts":true}`},
		{"id": rows[1]["id"], "out": "```json\n{\"contradicts\":false}\n```"},
		{"id": "999-998", "out": `{"contradicts":true}`}, // 不在导出清单里 → 丢弃
	})
	out, err = runCLI(t, "note", "links", "--judge", "--import", resPath, "--from", exportPath, "--db", dbPath)
	if err != nil {
		t.Fatalf("--import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "相反 1 对") || !strings.Contains(out, "不矛盾 1 对") || !strings.Contains(out, "丢弃 1 条") {
		t.Fatalf("回写统计不对：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	links, err := db.ListNoteLinks(src, 10)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[int64]string{}
	for _, l := range links {
		kinds[l.Dst] = l.Kind
	}
	if kinds[opp] != "contradicts" {
		t.Fatalf("相反的那对应写 contradicts：%+v", kinds)
	}
	if kinds[comp] != "compatible" {
		t.Fatalf("不矛盾的那对应留 compatible 标记：%+v", kinds)
	}
	// 判过的不会再被导出（不重复花模型调用）
	again := filepath.Join(dir, "pairs2.jsonl")
	out, err = runCLI(t, "note", "links", "--judge", "--export", again, "--db", dbPath, "--limit", "10")
	if err != nil {
		t.Fatalf("二次导出: %v\n%s", err, out)
	}
	if !strings.Contains(out, "没有待判的笔记对") {
		t.Fatalf("判过的不该再导出：\n%s", out)
	}
	_ = fmt.Sprint()
}
