package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestSchemaFresh 空库建的是**最新版单份 schema**，且不再有历史死表。
//
// 这条替代了原来的"逐版迁移"测试：2026-11-25 未发布前把 14 个增量迁移 squash 成一份。
// 现在最该守的不变量是**schema.sql 里不要再长出没有人读的表** —— 上一轮有 12 张
// 零引用表（event_symbols / jobs / facts / entities / edges / observations …）就是这么长出来的。
func TestSchemaFresh(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var v int
	if err := db.R().QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != SchemaVersion {
		t.Fatalf("user_version = %d, 期望 %d", v, SchemaVersion)
	}
	if want := strconv.Itoa(SchemaVersion); func() bool {
		got, err := db.MetaGet("schema_version")
		return err != nil || got != want
	}() {
		got, _ := db.MetaGet("schema_version")
		t.Fatalf("meta.schema_version = %q，期望 %s", got, want)
	}

	// 该有的表都在（按"业务真的会读它们"挑，不是抄 schema.sql）
	for _, name := range []string{
		"meta", "sources", "sessions", "events", "event_blobs", "events_fts", "events_trgm", "events_cjk",
		"notes", "notes_fts", "notes_cjk",
		"pages", "pages_fts", "page_sessions", "page_revisions",
		"session_queries", "session_queries_fts", "session_queries_cjk",
		"session_vectors",
		"docs", "doc_chunks", "doc_chunks_fts",
		"cards", "cards_fts",
		"bench_results", "inject_log", "query_log", "embeddings",
		"session_commits", "deep_cache", "facts",
		// v14：实体与关系层（派生数据，读取端在 B1/B2 落）
		"entities", "entity_mentions", "relations",
	} {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?1`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			t.Fatalf("schema 缺表 %s", name)
		}
	}

	// 死表必须不存在（squash 的意义就在这里）
	//
	// ⚠️ `entities` 2026-11-29 从这份清单里拿掉了：v14 把实体层**启用**了（schema_v14.sql），
	// 它与 `db prune` 的 deadTables 同源 —— 留着会把刚建的表当成死表删掉。
	for _, name := range []string{
		"event_symbols", "repo_notes", "handoffs", "tombstones", "jobs", "llm_calls",
		"facts_fts", "edges", "observations", "observation_evidence",
		"lsa_docs", "lsa_meta", "lsa_terms",
	} {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?1`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("零引用表 %s 又被建出来了（schema.sql 里该删的没删干净）", name)
		}
	}

	// 五列半成品列必须不存在（它们从没被写过：真机 484 会话全 NULL，2026-11-25 删）
	for _, col := range []string{"abstract", "files_json", "outcome", "tokens_est", "git_rev"} {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = ?1`, col).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("sessions.%s 又被加回来了（这一列没有任何写入方，见 schema.sql 注释）", col)
		}
	}

	// 视图必须能真的跑起来：底表被删掉的“坏视图”平时不报错，直到某次 DDL 要重解析 schema
	// （v4 的 ALTER TABLE … DROP COLUMN 就撞上了 v_cost_by_day / v_jobs_pending）。
	rows, err := db.R().Query(`SELECT name FROM sqlite_master WHERE type = 'view' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var views []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		views = append(views, name)
	}
	rows.Close()
	if len(views) == 0 {
		t.Fatal("v_source_health 是唯一要留的视图，怎么一个都没了")
	}
	for _, v := range views {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM ` + v).Scan(&n); err != nil {
			t.Fatalf("视图 %s 跑不起来（底表被删了？）：%v", v, err)
		}
	}

	// notes.prev_text 直接在建表语句里（不再是"先建表再 ALTER"）
	var hasPrev int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('notes') WHERE name = 'prev_text'`).Scan(&hasPrev); err != nil {
		t.Fatal(err)
	}
	if hasPrev != 1 {
		t.Fatal("notes 应该有 prev_text 列（note review 的 diff 依赖它）")
	}
	// v14 的列必须直接在建表语句里（迁移侧走 ensureV14Columns 幂等补列，两边要等价）
	for _, c := range []struct{ table, column string }{
		{"doc_chunks", "heading"}, {"doc_chunks", "text_rel"},
		{"facts", "project_raw"}, {"notes", "project_raw"}, {"cards", "project_raw"},
	} {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?1) WHERE name = ?2`, c.table, c.column).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("%s 缺 %s 列（v14 的加列在 schema.sql 与迁移里不一致）", c.table, c.column)
		}
	}
	// doc_chunks_fts 必须带上 v14 的两列 —— 漏了会让 A1 的"面包屑/路径加权"静默失效
	docFTS, err := db.R().Query(`SELECT COUNT(*) FROM pragma_table_info('doc_chunks_fts') WHERE name IN ('heading','text_rel','text','text_bigram')`)
	if err != nil {
		t.Fatal(err)
	}
	var nf int
	if docFTS.Next() {
		if err := docFTS.Scan(&nf); err != nil {
			docFTS.Close()
			t.Fatal(err)
		}
	}
	docFTS.Close()
	if nf != 4 {
		t.Fatalf("doc_chunks_fts 应有 4 列（heading/text/text_rel/text_bigram），得到 %d", nf)
	}

	// FTS 触发器要齐（漏 UPDATE 触发器会让"改了文本查不到"，实测踩过）
	var trig int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name IN
		('notes_ai','notes_ad','notes_au','events_ai','events_ad','events_au','cards_ai','cards_ad','cards_au')`).Scan(&trig); err != nil {
		t.Fatal(err)
	}
	if trig != 9 {
		names := []string{}
		rows, _ := db.R().Query(`SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name`)
		for rows.Next() {
			var n string
			_ = rows.Scan(&n)
			names = append(names, n)
		}
		rows.Close()
		sort.Strings(names)
		t.Fatalf("FTS 触发器应齐 9 支，得到 %d：%s", trig, strings.Join(names, ","))
	}
}

// TestSchemaNewerDBUntouched 库比代码新（user_version 更大）时不许动它。
//
// 场景很真实：用户临时跑了旧二进制 / 从另一台机器拷了更新的库过来。
// 自动"降级"或盲目重建都会毁数据，所以规则是：什么都不做。
func TestSchemaNewerDBUntouched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "newer.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO meta(key,value) VALUES('marker','keep')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("打开更新的库不该报错：%v", err)
	}
	defer db2.Close()
	var v int
	if err := db2.R().QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != 99 {
		t.Fatalf("不许改库的版本号：%d", v)
	}
	if got, _ := db2.MetaGet("marker"); got != "keep" {
		t.Fatalf("不许动库里的数据：%q", got)
	}
}

// TestMigrationSQLContract 迁移脚本的三条硬规矩。
//
// 踩过的坑都写在这里：v2 是第一次真正用迁移机制，所以把它钉死 ——
//  1. 版本链要连续（1→2 有脚本，SchemaVersion 自己不能有）；
//  2. **脚本必须自己写 PRAGMA user_version**（ensureSchema 只按本地循环变量推进，
//     漏了会导致每次打开都重跑迁移，1 GB 库上每次都是十分钟的意外）；
//  3. 空库不走迁移（直接应用 schema.sql）。
func TestMigrationSQLContract(t *testing.T) {
	if got := MigrationSQL(SchemaVersion); got != "" {
		t.Fatalf("当前版本不该有迁移脚本：%d 字节", len(got))
	}
	if got := MigrationSQL(0); got != "" {
		t.Fatal("空库不走迁移（直接应用 schema.sql）")
	}
	if legit := MigrationSQL(1); len(legit) == 0 {
		t.Fatal("v1→v2 应有迁移脚本")
	}
	// 版本链连续：每个 v < SchemaVersion 都要有脚本，且脚本自己推进版本
	for v := 1; v < SchemaVersion; v++ {
		stmt := MigrationSQL(v)
		if stmt == "" {
			t.Fatalf("v%d → v%d 缺迁移脚本", v, v+1)
		}
		if !strings.Contains(stmt, fmt.Sprintf("PRAGMA user_version = %d", v+1)) {
			t.Fatalf("v%d 的迁移脚本没写 PRAGMA user_version = %d（会每次打开都重跑）", v, v+1)
		}
	}
	_ = sql.ErrNoRows
}
