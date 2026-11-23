package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// TestCardUpsertAndRebuild 卡的写/读/重建判定。
//
// 守两件事：① 一个会话只有一张卡（session_id UNIQUE，重建是覆盖不是追加）；
// ② "要不要重建"用 last_event 判（事件 id 单调），不是时间戳（会因游标重读而乱）。
func TestCardUpsertAndRebuild(t *testing.T) {
	db, err := Open(t.TempDir() + "/mnemo.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s1','pi','pi','/p', 100, '沙箱构建失败', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('s1', 1, 100, 'user', 'turn', '沙箱里跑构建脚本总失败', '沙箱里跑构建脚本总失败', 'h1')`); err != nil {
		t.Fatal(err)
	}

	// 没有卡 → 需要建
	need, err := db.CardsNeedingBuild(0)
	if err != nil || len(need) != 1 || need[0] != "s1" {
		t.Fatalf("没有卡时应需要建：%v %v", need, err)
	}

	if _, err := db.UpsertCard(Card{SessionID: "s1", Project: "/p", Title: "沙箱构建失败",
		Digest: "结论:用 sandbox.sh", Keywords: "sandbox", EventsN: 1, LastEvent: 1, TS: 100}); err != nil {
		t.Fatal(err)
	}
	// 建完就不需要了
	if need, _ := db.CardsNeedingBuild(0); len(need) != 0 {
		t.Fatalf("建完不该再需要：%v", need)
	}

	// 新事件进来 → 需要重建
	if _, err := db.W().Exec(`INSERT INTO events(session_id, turn_idx, ts, role, kind, text, text_norm, hash)
		VALUES ('s1', 2, 200, 'assistant', 'turn', '又一条结论', '又一条结论', 'h2')`); err != nil {
		t.Fatal(err)
	}
	if need, _ := db.CardsNeedingBuild(0); len(need) != 1 {
		t.Fatalf("有新事件应需要重建：%v", need)
	}

	// 覆盖写：还是只有一张卡
	if _, err := db.UpsertCard(Card{SessionID: "s1", Project: "/p", Title: "沙箱构建失败 v2",
		Digest: "结论:v2", EventsN: 2, LastEvent: 2, TS: 100}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM cards`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("一个会话只该有一张卡，得到 %d %v", n, err)
	}
	c, err := db.CardBySessionID("s1")
	if err != nil {
		t.Fatal(err)
	}
	if c.Title != "沙箱构建失败 v2" || c.LastEvent != 2 {
		t.Fatalf("覆盖写没生效：%+v", c)
	}
	// FTS 也要跟着更新（触发器：删旧 + 插新）
	var fts int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM cards_fts WHERE cards_fts MATCH '"v2"'`).Scan(&fts); err != nil || fts != 1 {
		t.Fatalf("FTS 应能查到新内容：%d %v", fts, err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM cards_fts WHERE cards_fts MATCH '"sandbox"'`).Scan(&fts); err != nil || fts != 0 {
		t.Fatalf("旧内容应从 FTS 消失：%d %v", fts, err)
	}

	// 软删会话后既不算覆盖也不该再建
	if _, err := db.W().Exec(`UPDATE sessions SET deleted_at = 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if need, _ := db.CardsNeedingBuild(0); len(need) != 0 {
		t.Fatalf("被忘掉的会话不该重建：%v", need)
	}
	with, total, err := db.CardCoverage()
	if err != nil || with != 0 || total != 0 {
		t.Fatalf("覆盖率应按未删除会话算：%d/%d %v", with, total, err)
	}
	if _, err := db.CardBySessionID("nope"); err != sql.ErrNoRows {
		t.Fatalf("不存在的卡应返回 ErrNoRows，得到 %v", err)
	}
}

// TestCardLeadRoundTrip lead 列（v8）要能写能读，且不改 text/FTS 口径。
func TestCardLeadRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s1','pi','pi','/tmp/proj', 100, '标题', 1)`); err != nil {
		t.Fatal(err)
	}
	card := Card{SessionID: "s1", Title: "标题", Digest: "结论:完整的结论段 ; 第二句", Lead: "首屏那一句",
		Keywords: "关键词", TS: 100}
	if _, err := db.UpsertCard(card); err != nil {
		t.Fatal(err)
	}
	got, err := db.CardBySessionID("s1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Lead != "首屏那一句" {
		t.Fatalf("lead 没读回来：%q", got.Lead)
	}
	// text 不该含 lead（召回口径不动）
	if strings.Contains(got.Text, "首屏那一句") {
		t.Fatalf("lead 混进检索正文了：%q", got.Text)
	}
	// 覆盖写：lead 跟着更新
	card.Lead = "第二版首屏"
	if _, err := db.UpsertCard(card); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.CardBySessionID("s1"); got.Lead != "第二版首屏" {
		t.Fatalf("lead 覆盖写失败：%q", got.Lead)
	}
	// 批量读也带上
	batch, err := db.CardsBySessionIDs([]string{"s1"})
	if err != nil || batch["s1"].Lead != "第二版首屏" {
		t.Fatalf("批量读没带 lead：%+v %v", batch, err)
	}
}
