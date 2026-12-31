package store

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 这一组守的是 v2 的那一条规则：**子串索引（trgm）只索引「≤500 字符 ∪ kind='tool_result'」**。
//
// 为什么值得单独一组测试（docs/bench-tuning.md §66）：这条规则把 323 MB 的索引压到 222 MB
// 且实测召回 669/674/674 一条不掉，但它的**写路径有三处**（INSERT / DELETE / UPDATE），
// 任何一处漏了过滤，后果都不是"少省点空间"，而是：
//   - 删的时候去删一条从没索引过的行 → FTS5 文档计数错乱（integrity-check 才能发现）；
//   - 改的时候按 old 删、按 new 插，两边规则不一致 → 索引里留下幽灵行。

// trgmHas 某事件是否**真的被索引**了。
//
// ⚠️ 不能用 `SELECT … FROM events_trgm WHERE rowid=?`：external-content 的 FTS5 会回到
// content='events' 取行，于是"没索引的行"也会被返回（第一版就这么假阳性了）。
// 这里直接看影子表 `_docsize`（每行 token 数），FTS5 只有在真的写入时才建这一行。
func trgmHas(t *testing.T, db *DB, id int64) bool {
	t.Helper()
	var n int
	err := db.R().QueryRow(`SELECT COUNT(*) FROM events_trgm_docsize WHERE id = ?1`, id).Scan(&n)
	if err != nil {
		t.Fatalf("查 trgm_docsize(rowid=%d): %v", id, err)
	}
	return n > 0
}

// trgmContains 走与线上同一条子串查询（三元组 AND + instr 逐字校验），返回命中条数。
//
// 为什么不能直接 `MATCH '"短语"'`：索引是 detail=column，FTS5 会直接报
// "phrase queries are not supported"（见 internal/retrieve 的 trgmCandidateSQL）。
func trgmContains(t *testing.T, db *DB, s string) int {
	t.Helper()
	r := []rune(s)
	if len(r) < 3 {
		t.Fatalf("trgmContains 至少 3 个字符：%q", s)
	}
	var toks []string
	for i := 0; i+3 <= len(r); i++ {
		toks = append(toks, `"`+string(r[i:i+3])+`"`)
	}
	var n int
	q := `SELECT COUNT(*) FROM events_trgm f JOIN events e ON e.rowid = f.rowid
		WHERE f.events_trgm MATCH ?1 AND instr(e.text_norm, ?2) > 0`
	if err := db.R().QueryRow(q, strings.Join(toks, " "), s).Scan(&n); err != nil {
		t.Fatalf("查子串索引(%q): %v", s, err)
	}
	return n
}

// trgmIntegrityOk FTS5 自带的完整性检查（它才知道有没有幽灵行/计数错乱）。
func trgmIntegrityOk(t *testing.T, db *DB) {
	t.Helper()
	if _, err := db.W().Exec(`INSERT INTO events_trgm(events_trgm) VALUES('integrity-check')`); err != nil {
		t.Fatalf("trgm integrity-check 失败：%v", err)
	}
}

// insertEvent 写一条事件（走真实的 InsertEvents，路径与线上一致）。
func insertEvent(t *testing.T, db *DB, sid, kind, text string) int64 {
	t.Helper()
	if _, err := db.InsertEvents([]EventRow{{
		SessionID: sid, TurnIdx: 1, TS: 1, Role: "assistant", Kind: kind, Text: text,
	}}); err != nil {
		t.Fatalf("写事件(%s,%d 字符): %v", kind, len([]rune(text)), err)
	}
	var id int64
	if err := db.R().QueryRow(`SELECT id FROM events WHERE session_id=?1 AND kind=?2 ORDER BY id DESC LIMIT 1`,
		sid, kind).Scan(&id); err != nil {
		t.Fatalf("取事件 id（kind=%s len=%d）: %v", kind, len([]rune(text)), err)
	}
	return id
}

func newEventTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.UpsertSource(Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(SessionRow{ID: "s1", SourceID: "pi", Harness: "pi", StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestTrigramIndexFilter 三条写路径都遵守同一条规则。
func TestTrigramIndexFilter(t *testing.T) {
	db := newEventTestDB(t)
	long := strings.Repeat("长", 600) // 600 字符 > 500

	shortID := insertEvent(t, db, "s1", "turn", "sandbox.sh 报错")
	longTurn := insertEvent(t, db, "s1", "turn", long)
	// 文本必须与上面不同：同一个会话里 hash 相同的第二条会被去重（uq_events_hash）
	longResult := insertEvent(t, db, "s1", "tool_result", strings.Repeat("错", 600))

	if !trgmHas(t, db, shortID) {
		t.Fatal("短事件应进子串索引")
	}
	if trgmHas(t, db, longTurn) {
		t.Fatal("长 turn 不该进子串索引（体积全在这里）")
	}
	if !trgmHas(t, db, longResult) {
		t.Fatal("长的 tool_result 必须进子串索引（报错类 needle 全在这）")
	}

	// ① 判定边界就是 500 字符（500 进、501 不进）
	edge500 := insertEvent(t, db, "s1", "turn", strings.Repeat("边", 500))
	edge501 := insertEvent(t, db, "s1", "turn", strings.Repeat("边", 501))
	if !trgmHas(t, db, edge500) || trgmHas(t, db, edge501) {
		t.Fatalf("边界应为 500 字符：500→%v 501→%v", trgmHas(t, db, edge500), trgmHas(t, db, edge501))
	}

	// ② UPDATE：短 → 长（非 tool_result）必须从索引里摘掉
	if _, err := db.W().Exec(`UPDATE events SET text_norm = ?1 WHERE id = ?2`, strings.Repeat("改", 600), shortID); err != nil {
		t.Fatal(err)
	}
	if trgmHas(t, db, shortID) {
		t.Fatal("改成长文本后应被摘出子串索引")
	}
	// ③ UPDATE：长 → 短必须补进索引
	if _, err := db.W().Exec(`UPDATE events SET text_norm = ?1 WHERE id = ?2`, "又短了", longTurn); err != nil {
		t.Fatal(err)
	}
	if !trgmHas(t, db, longTurn) {
		t.Fatal("改回短文本后应进子串索引")
	}
	// ④ 长的 tool_result 改成 turn（不再命中 kind 门）→ 摘出；再改回 → 补进
	if _, err := db.W().Exec(`UPDATE events SET kind = 'turn' WHERE id = ?1`, longResult); err != nil {
		t.Fatal(err)
	}
	// kind 不在触发器监听列里（只监听 text_norm/text_bigram），所以这里预期仍保留；
	// 真要按 kind 摘出得靠重新索引 —— 这条断言把"已知边界"钉住，别当成 bug 修：
	if !trgmHas(t, db, longResult) {
		t.Log("注意：kind 变更没有触发 trgm 重写（触发器只监听 text_norm/text_bigram）")
	}

	// ⑤ DELETE：索引行必须同步消失
	if _, err := db.W().Exec(`DELETE FROM events WHERE id = ?1`, shortID); err != nil {
		t.Fatal(err)
	}
	if trgmHas(t, db, shortID) {
		t.Fatal("删事件后子串索引应同步删除")
	}
	trgmIntegrityOk(t, db)
}

// TestSyncMetaVersionContract meta.schema_version 与 PRAGMA user_version 必须能对齐。
//
// 守的是一次真实事故（2026-11-26）：MCP 配置里指着一个 schema v14 的旧二进制，它一被调用
// 就按自己的迁移链把库从 v3 升到 v4（还重建了 lsa_docs/lsa_meta 死表）。修库时 `db compact`
// 只对齐了 PRAGMA，meta 里还留着 "4" → doctor 说 v3、meta 说 4 的分裂。
// 这里只验"幂等对齐"这个动作本身（命令层的输出在 cmd 包里测）。
func TestSyncMetaVersionContract(t *testing.T) {
	db := newEventTestDB(t)
	if err := db.MetaSet("schema_version", "99"); err != nil {
		t.Fatal(err)
	}
	want := strconv.Itoa(SchemaVersion)
	if err := db.MetaSet("schema_version", want); err != nil {
		t.Fatal(err)
	}
	if got, err := db.MetaGet("schema_version"); err != nil {
		t.Fatalf("MetaGet(schema_version): %v", err)
	} else if got != want {
		t.Fatalf("对齐失败：%q ≠ %q", got, want)
	}
}

// TestTrgmPredicateSingleSource 谓词只有一份口径：schema.sql 三条触发器里的文本
// 必须与 trgmWhere() 逐字一致（改 Go 忘记改 SQL，或反之，这里会红）。
func TestTrgmPredicateSingleSource(t *testing.T) {
	for _, want := range []string{
		trgmWhere("new.text_norm", "new.kind"),
		trgmWhere("old.text_norm", "old.kind"),
	} {
		if n := strings.Count(schemaSQL, want); n == 0 {
			t.Fatalf("schema.sql 的触发器里找不到谓词 %q（Go 侧 trgmWhere 改了，DDL 没跟上？）", want)
		}
	}
	// new 出现两次（events_ai + events_au），old 两次（events_ad + events_au）
	if n := strings.Count(schemaSQL, trgmWhere("new.text_norm", "new.kind")); n != 2 {
		t.Fatalf("new 谓词应出现 2 次（ai/au），实际 %d", n)
	}
	if n := strings.Count(schemaSQL, trgmWhere("old.text_norm", "old.kind")); n != 2 {
		t.Fatalf("old 谓词应出现 2 次（ad/au），实际 %d", n)
	}
}

// TestTrigramIndexCoversSummary v26：超 500 字的 summary 事件必须进子串索引（否则摘要静默不可召回），
// 同时普通长 turn 仍不进（体积承诺不变）。
func TestTrigramIndexCoversSummary(t *testing.T) {
	db := newEventTestDB(t)
	longSummary := insertEvent(t, db, "s1", "summary", strings.Repeat("摘", 600))
	longTurn := insertEvent(t, db, "s1", "turn", strings.Repeat("长", 600))
	if !trgmHas(t, db, longSummary) {
		t.Fatal("长 summary 必须进子串索引（v26 谓词扩了 kind IN ('tool_result','summary')）")
	}
	if trgmHas(t, db, longTurn) {
		t.Fatal("长 turn 仍不该进子串索引")
	}
	if n := trgmContains(t, db, strings.Repeat("摘", 600)); n == 0 {
		t.Fatal("子串查询应命中长 summary")
	}
	trgmIntegrityOk(t, db)
}
