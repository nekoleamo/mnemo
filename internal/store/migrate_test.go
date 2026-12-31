package store

import (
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
		if err != nil {
			t.Fatalf("MetaGet(schema_version): %v", err)
		}
		return got != want
	}() {
		got, err := db.MetaGet("schema_version")
		if err != nil {
			t.Fatalf("MetaGet(schema_version): %v", err)
		}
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
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 sqlite_master 失败（不能吞 rows.Err）：%v", err)
	}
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
	// v14/v15 的列必须直接在建表语句里（升级侧走 ensureColumns 幂等补列，两条路径必须等价）
	for _, c := range []struct{ table, column string }{
		{"doc_chunks", "heading"}, {"doc_chunks", "text_rel"},
		{"facts", "project_raw"}, {"notes", "project_raw"}, {"cards", "project_raw"},
		{"note_links", "origin"}, {"note_links", "evidence"}, {"note_links", "why"}, {"note_links", "stale"},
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
	if err := docFTS.Err(); err != nil {
		docFTS.Close()
		t.Fatalf("读 doc_chunks_fts 列信息失败（不能吞 rows.Err）：%v", err)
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
		// 诊断名单必须与上面的计数同一口径（只列这 9 支）：schema 现有 21 支触发器，
		// 全表列出会把无关名字糊进排查信息（2026-12-30 审查）。
		rows, err := db.R().Query(`SELECT name FROM sqlite_master WHERE type='trigger' AND name IN
			('notes_ai','notes_ad','notes_au','events_ai','events_ad','events_au','cards_ai','cards_ad','cards_au')
			ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			names = append(names, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("遍历触发器失败（不能吞 rows.Err）：%v", err)
		}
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
	if got, err := db2.MetaGet("marker"); err != nil {
		t.Fatalf("MetaGet(marker): %v", err)
	} else if got != "keep" {
		t.Fatalf("不许动库里的数据：%q", got)
	}
}

// TestEnsureColumnsCoverSchema ensureColumns 里的每一列，在 schema.sql 建出来的新库里都存在。
//
// 守的是单一 schema 之后最容易犯的错：加了列、只改了一边。两种写法（建表语句 / ALTER 清单）
// 不一致时，新库与升级库就会静默分叉，那正是这本文件上面两条测试要盯的“静默”之前的前一步。
//
// 反向（schema.sql 有列、清单里没有）由 migrate_release_test 的 assertSameColumns 拓——
// 它拿上一版库升级，漏写一行就红灯。
func TestEnsureColumnsCoverSchema(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range columnSteps() {
		var n int
		if err := db.R().QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?1) WHERE name = ?2`, c.table, c.column).Scan(&n); err != nil {
			t.Fatalf("%s.%s: %v", c.table, c.column, err)
		}
		if n != 1 {
			t.Fatalf("schema.sql 里 %s 缺 %s 列（ensureColumns 有、建表语句没有）", c.table, c.column)
		}
	}
}

// TestMigrationV24AddsBenchEmbedModelColumn 守 v25 的迁移归位：
// v24 库的 bench_results 没有 embed_model 列（当时是写路径临时 ALTER 补的，不走 schema.sql + ensureColumns）。
// 升到 v25 必须由正规路径补列：旧行读成空串（不可归因），写路径不再自己改表。
func TestMigrationV24AddsBenchEmbedModelColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v24.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/x/old.jsonl", "pro", "", []BenchResult{{Kind: "合计", N: 1, Hit1: 1}}, 1,
		BenchProvenance{Version: "v1"}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// 退回 v24 形态：去掉 embed_model 列 + 版本号退回 24
	for _, stmt := range []string{
		`ALTER TABLE bench_results DROP COLUMN embed_model`,
		`PRAGMA user_version = 24`,
		`UPDATE meta SET value = '24' WHERE key = 'schema_version'`,
	} {
		if _, err := db.W().Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	db.Close()

	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var has int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('bench_results') WHERE name = 'embed_model'`).Scan(&has); err != nil || has != 1 {
		t.Fatalf("升到 v25 后应补上 bench_results.embed_model 列（has=%d err=%v）", has, err)
	}
	rows, err := db.LatestBenchResults()
	if err != nil || len(rows) != 1 {
		t.Fatalf("旧行应照常读回：rows=%d err=%v", len(rows), err)
	}
	if rows[0].EmbedModel != "" {
		t.Fatalf("v24 旧行的 embed_model 应是空串（不可归因），拿到 %q", rows[0].EmbedModel)
	}
	if v, err := db.MetaGet("schema_version"); err != nil {
		t.Fatalf("MetaGet(schema_version): %v", err)
	} else if v != strconv.Itoa(SchemaVersion) {
		t.Fatalf("meta.schema_version 应升到 %d，实际 %q", SchemaVersion, v)
	}
}

// TestMigrationSQLContract 已随“单一 schema”退场（2026-11-30）：
// 不再有 schema_vN.sql，也就不存在“版本链要连续 / 脚本必须自己写 PRAGMA user_version”这两条规矩。
// 现在守升级的是本文件上面的 ensureColumns 契约 + migrate_release_test 的“上一版库能升上来”。
