package store

import (
	"path/filepath"
	"testing"
)

// entTestDB 一个建好 source/session 的库（外键要满足），并预置几行源数据。
func entTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root, enabled) VALUES('pi','jsonl','/tmp/x',1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", Project: "mnemo", Cwd: "/w/mnemo"}); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestMentionsIdempotent 重复抽不产生重复行；改了文本则**整条替换**（不留旧提及）。
//
// 为什么这条最要紧：maintain 每 30 分钟跑一次，抽取但凡不幂等，实体表就会随时间膨胀，
// 而 `ent find` 的排序完全建立在"提及次数"上 —— 重复计数会让噪声实体的排名一路往上爬。
func TestMentionsIdempotent(t *testing.T) {
	db := entTestDB(t)
	id, err := db.AddNote(Note{Project: "mnemo", Kind: "decision", Text: "服务在 127.0.0.1:18201 上，模型用 Qwen3-Embedding-0.6B"})
	if err != nil {
		t.Fatal(err)
	}
	st1, err := db.ExtractEntities(0)
	if err != nil {
		t.Fatal(err)
	}
	if st1.Notes != 1 || st1.Mentions < 2 {
		t.Fatalf("第一轮应处理 1 条笔记、抽到 ≥2 条提及：%+v", st1)
	}
	total1, mentions1, _, err := db.EntStats()
	if err != nil {
		t.Fatal(err)
	}
	if total1 == 0 || mentions1 == 0 {
		t.Fatalf("抽完应有实体与提及：%d / %d", total1, mentions1)
	}

	// 再跑一次：水位已到，什么都不处理
	st2, err := db.ExtractEntities(0)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Notes+st2.Facts+st2.DocChunks != 0 {
		t.Fatalf("水位之后不该再处理：%+v", st2)
	}
	if total2, mentions2, _, _ := db.EntStats(); total2 != total1 || mentions2 != mentions1 {
		t.Fatalf("重复抽改变了计数：%d/%d → %d/%d", total1, mentions1, total2, mentions2)
	}

	// 改文本 → 重置水位后重抽：旧提及必须被替换掉（端口 18201 应消失）
	if _, err := db.W().Exec(`UPDATE notes SET text = '改成 127.0.0.1:19999 了', updated_at = updated_at + 1 WHERE id = ?1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`DELETE FROM meta WHERE key = ?1`, entWMNote); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExtractEntities(0); err != nil {
		t.Fatal(err)
	}
	var old int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM entity_mentions m JOIN entities e ON e.id = m.entity_id
		WHERE e.kind='port' AND e.key='18201'`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if old != 0 {
		t.Fatalf("改文本后旧提及应被删掉，还剩 %d 条 18201", old)
	}
	var neu int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM entity_mentions m JOIN entities e ON e.id = m.entity_id
		WHERE e.kind='port' AND e.key='19999'`).Scan(&neu); err != nil {
		t.Fatal(err)
	}
	if neu != 1 {
		t.Fatalf("新端口应有 1 条提及，得到 %d", neu)
	}
}

// TestEntFindGroupsByKind 同一个词横跨两类时，两类都列出来（CLI 按 kind 分组显示）。
//
// 为什么要测：`ent find 8080` 既可能是一个端口，也可能出现在路径里；只返回"最像的一类"
// 会让人以为另一类不存在 —— 这个索引的用途就是"这个词在这个仓库里都指向什么"。
func TestEntFindGroupsByKind(t *testing.T) {
	db := entTestDB(t)
	if _, err := db.AddNote(Note{Project: "mnemo", Kind: "gotcha", Text: "端口 18400 被占用时，改 MNEMO_PORT_HTTP，见 docs/ports.md"}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := db.UpsertFacts([]Fact{{Project: "mnemo", Subject: "embedding 服务在哪", Claim: "监听 127.0.0.1:18201"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExtractEntities(0); err != nil {
		t.Fatal(err)
	}

	rows, err := db.EntFind("18400", "", 10, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Kind != "port" || rows[0].Key != "18400" {
		t.Fatalf("应只命中端口 18400：%+v", rows)
	}
	if len(rows[0].Mentions) != 1 || rows[0].Mentions[0].Ref != "note:1" {
		t.Fatalf("提及应带 note:1 引用：%+v", rows[0].Mentions)
	}
	// 按 kind 过滤
	if got, err := db.EntFind("18400", "env", 10, 3); err != nil || len(got) != 0 {
		t.Fatalf("--kind env 不该命中端口：%+v %v", got, err)
	}
	// 跨源：同一个端口在 fact 里 → 引用是 fact:N
	facts, err := db.EntFind("18201", "", 10, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) == 0 || facts[0].Mentions[0].Ref[:5] != "fact:" {
		t.Fatalf("18201 应来自 fact 源：%+v", facts)
	}
	// ls：一类实体按次数排序
	list, err := db.EntList("port", 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) == 0 || list[0].Kind != "port" {
		t.Fatalf("EntList 应只返回 port：%+v", list)
	}
}

// TestEntStatsBacklog 未抽水位：处理完之后 backlog 归零，新加一行后又变 1。
func TestEntStatsBacklog(t *testing.T) {
	db := entTestDB(t)
	if _, err := db.AddNote(Note{Project: "mnemo", Kind: "decision", Text: "端口 8080"}); err != nil {
		t.Fatal(err)
	}
	if n, _, _, err := db.EntBacklog(); err != nil || n != 1 {
		t.Fatalf("抽之前 notes backlog 应为 1：%d %v", n, err)
	}
	if _, err := db.ExtractEntities(0); err != nil {
		t.Fatal(err)
	}
	if n, f, d, err := db.EntBacklog(); err != nil || n+f+d != 0 {
		t.Fatalf("抽完 backlog 应归零：%d/%d/%d %v", n, f, d, err)
	}
	if _, err := db.AddNote(Note{Project: "mnemo", Kind: "decision", Text: "又一条"}); err != nil {
		t.Fatal(err)
	}
	if n, _, _, err := db.EntBacklog(); err != nil || n != 1 {
		t.Fatalf("新增一条后 backlog 应为 1：%d %v", n, err)
	}
}
