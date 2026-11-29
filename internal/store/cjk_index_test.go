package store

import (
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
