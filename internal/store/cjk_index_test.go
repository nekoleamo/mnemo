package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// 这一组守的是 schema v4 的那条改动：**`events.text_bigram` 列删掉，bigram 只活在 contentless
// 的 `events_cjk` 索引里**（docs/bench-tuning.md §67）。
//
// 为什么值得单独一组（写路径有三处，漏一处都不是"少省点空间"）：
//   - 触发器只管 events_fts / events_trgm；events_cjk 是 contentless（content=''），
//     legacy 的 `VALUES('delete',…)` 会直接报错，所以它的写 / 改 / 删全在 Go 侧；
//   - 漏写 → 新事件中文搜不到（静默）；
//   - 漏删 → 幽灵行：旧内容的 bigram 还在索引里，一条 MATCH 就能查回"已经删掉/打码掉"的文本，
//     而这只在 `integrity-check` 里才现形。

// cjkHas 某 rowid 在 cjk 索引里是否有活行。
//
// contentless 表读不到内容列，但 rowid 与 MATCH 都能用（这也是召回侧的全部用法）。
func cjkHas(t *testing.T, db *DB, id int64) bool {
	t.Helper()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_cjk WHERE rowid = ?1`, id).Scan(&n); err != nil {
		t.Fatalf("查 events_cjk(rowid=%d): %v", id, err)
	}
	return n > 0
}

// cjkMatches s 的 bigram 短语命中几条（与线上 cjk 通道同一种查询：短语 + bm25/自然序）。
func cjkMatches(t *testing.T, db *DB, s string) int {
	t.Helper()
	phrase := strings.Join(strings.Fields(Bigrams(Normalize(s))), " ")
	if phrase == "" {
		return 0
	}
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events_cjk WHERE events_cjk MATCH ?1`, `"`+phrase+`"`).Scan(&n); err != nil {
		t.Fatalf("查 cjk 短语 %q: %v", phrase, err)
	}
	return n
}

// cjkIntegrityOk contentless FTS5 自带的完整性检查（幽灵行 / 计数错乱只有它能发现）。
func cjkIntegrityOk(t *testing.T, db *DB) {
	t.Helper()
	if _, err := db.W().Exec(`INSERT INTO events_cjk(events_cjk) VALUES('integrity-check')`); err != nil {
		t.Fatalf("cjk integrity-check 失败：%v", err)
	}
}

// TestCJKIndexWritePaths 写 / 改 / 删三条路径都真的维护了 contentless 索引。
func TestCJKIndexWritePaths(t *testing.T) {
	db := newEventTestDB(t)

	// ① INSERT：走真实的 InsertEvents
	id := insertEvent(t, db, "s1", "turn", "把记忆系统搬到新机器")
	if !cjkHas(t, db, id) {
		t.Fatal("新事件应写进 cjk 索引")
	}
	if cjkMatches(t, db, "记忆") == 0 {
		t.Fatal("中文两字词应能命中（这是 cjk 索引存在的全部理由）")
	}
	if cjkMatches(t, db, "搬家") != 0 {
		t.Fatal("没过的一对 bigram 不该命中")
	}

	// ② UPDATE（打码路径）：旧文本的 bigram 必须消失、新文本的要进来
	secret := "ghp_" + strings.Repeat("abcdefgh", 3) + "01"
	// 关掉入库打码，单独造一条"带明文的存量事件"（模拟打码上线前就在库里的行）
	t.Setenv("MNEMO_REDACT", "0")
	leak := insertEvent(t, db, "s1", "turn", "口令 "+secret+" 别外传")
	t.Setenv("MNEMO_REDACT", "1")
	if cjkMatches(t, db, secret) == 0 {
		t.Fatal("前提没造好：明文应在 cjk 索引里")
	}
	if _, err := db.RedactScan(true, 0, 0); err != nil {
		t.Fatal(err)
	}
	if cjkMatches(t, db, secret) != 0 {
		t.Fatal("打码后 cjk 索引里还能查到明文（幽灵行）")
	}
	if !cjkHas(t, db, leak) || cjkMatches(t, db, "别外传") == 0 {
		t.Fatal("打码后上下文应仍可检索（打码不是删记忆）")
	}

	// ③ DELETE（forget --hard 级联）：索引行必须跟着走
	if _, err := db.ForgetSession("s1", true); err != nil {
		t.Fatal(err)
	}
	if cjkHas(t, db, id) || cjkMatches(t, db, "记忆") != 0 {
		t.Fatal("硬删会话后 cjk 索引应同步清空")
	}
	cjkIntegrityOk(t, db)
}

// TestCJKIndexMigrationV3toV4 老库（v3：bigram 存在 events 一列 + external-content 索引）打开时
// 会被迁移成 v4：先灌新表、再删列。
//
// 模拟方式：新 schema 建的库把 events_cjk 换回 v3 形态（external content）+ 加回 text_bigram 列 +
// 版本号改回 3，然后**重新 Open**（ensureSchema 会跑 schema_v4.sql）。
func TestCJKIndexMigrationV3toV4(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v3.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	id := insertEvent(t, db, "s1", "turn", "把记忆系统搬到新机器")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 用纯 SQL 把库退回 v3 的形态（不走 store，避免又按新规则写回去）
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE events_cjk`,
		`ALTER TABLE events ADD COLUMN text_bigram TEXT`,
		`CREATE VIRTUAL TABLE events_cjk USING fts5(
		   text_bigram, content='events', content_rowid='id',
		   tokenize="unicode61 remove_diacritics 0")`,
		`PRAGMA user_version = 3`,
		`UPDATE meta SET value = '3' WHERE key = 'schema_version'`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("模拟 v3 失败（%s）: %v", stmt[:30], err)
		}
	}
	if _, err := raw.Exec(`UPDATE events SET text_bigram = ?1 WHERE id = ?2`,
		Bigrams(Normalize("把记忆系统搬到新机器")), id); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO events_cjk(rowid, text_bigram) SELECT id, text_bigram FROM events`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	// 重新打开 → 自动迁移
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("迁移打开失败: %v", err)
	}
	defer db2.Close()

	// ① 列真的没了（contentless 化之后它不该再占空间）
	var cols int
	if err := db2.R().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('events') WHERE name = 'text_bigram'`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if cols != 0 {
		t.Fatal("迁移后 events.text_bigram 应被删掉")
	}
	// ② 存量 bigram 灌进了新表（不是"迁移完中文全丢"）
	if cjkMatches(t, db2, "记忆") == 0 {
		t.Fatal("迁移后存量事件的中文应还能命中")
	}
	// ③ 迁移后的写路径照旧生效（触发器不再碰 cjk，全靠 Go 侧）
	newID := insertEvent(t, db2, "s1", "turn", "另一台机器上的构建报错")
	if !cjkHas(t, db2, newID) || cjkMatches(t, db2, "构建") == 0 {
		t.Fatal("迁移后的 INSERT 没写进 cjk 索引")
	}
	// ④ 删也照旧
	if _, err := db2.W().Exec(`DELETE FROM events_cjk WHERE rowid = ?1`, newID); err != nil {
		t.Fatal(err)
	}
	if cjkHas(t, db2, newID) {
		t.Fatal("DELETE 没生效")
	}
	cjkIntegrityOk(t, db2)
}
