package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// 本文件守住的是**已发布版本的升级路径**。此前唯一守 schema 的是 TestSchemaFresh（空库建最新版），
// 而真实用户的库是"某个历史版本 + 一堆数据"，它升级后什么样**没有任何测试盯着**：
// migrate_test.go 只断言"每个 v 都有脚本、脚本里有 PRAGMA user_version"，
// 也就是"脚本存在"，不是"跑完还对"。

// releasedV8Schema 是 v0.1.0-rc2（已发布，SchemaVersion = 8）的建库脚本原文。
const releasedV8Schema = "testdata/schema_v8_release.sql"

// v8 是第一个真正发给用户之前的版本号，也是现在唯一还拿得到的"发布版起点"；
// v9/v10/v11 的迁移链就是从这里开始的。
const releasedV8 = 8

// releasedV13Schema 是 v0.1.0（已发布，SchemaVersion = 13）的建库脚本原文。
//
// 为什么还要专门加一个 v13 起点（而不是只靠 v8 那条链）：v8 → v14 一次跨 6 版，
// 中途的东西在一条链上顺序发生，**看不出"刚发布的那个版本升一版"会不会坏**。
// 而真实用户现在拿到的就是 v0.1.0 的库，第一个遇见 v14 的就是它。
const releasedV13Schema = "testdata/schema_v13_release.sql"
const releasedV13 = 13

// upgradeFromRelease 造一个"发布版 vX 库"：应用该版本的 schema.sql 原文，写几行用户数据，
// 再塞一张升级过程完全不认识的自建表（用户/第三方插件写进去的东西，迁移不该碰）。
func upgradeFromRelease(t *testing.T, fixPath string, version int) (dbPath string) {
	t.Helper()
	fix, err := os.ReadFile(fixPath)
	if err != nil {
		t.Fatalf("读 %s: %v", fixPath, err)
	}
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "released.db")
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec(string(fix)); err != nil {
		t.Fatalf("应用 v%d 历史 schema: %v", version, err)
	}
	for i := 0; i < 50; i++ {
		if _, err := raw.Exec(`INSERT INTO meta(key,value) VALUES(?1,?2)`,
			fmt.Sprintf("probe_%02d", i), fmt.Sprintf("v%d", i)); err != nil {
			t.Fatalf("写探针数据: %v", err)
		}
	}
	if _, err := raw.Exec(`CREATE TABLE user_probe(id INTEGER PRIMARY KEY, note TEXT NOT NULL)`); err != nil {
		t.Fatalf("建自建表: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO user_probe(note) VALUES('发给用户的数据')`); err != nil {
		t.Fatalf("写自建表: %v", err)
	}
	var v int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != version {
		t.Fatalf("fixture 的 user_version = %d，期望 %d（改了历史 schema 就得一起改这个常量）", v, version)
	}
	return dbPath
}

// upgradeFromV8 兼容旧调用点：v8 是第一个发布前起点。
func upgradeFromV8(t *testing.T) string {
	t.Helper()
	return upgradeFromRelease(t, releasedV8Schema, releasedV8)
}

// TestUpgradeFromReleasedV8 发布版 v8 库 → 最新版：数据在、对象齐、和全新库一模一样。
//
// 三条断言对应三种真实事故：
//  1. 版本号推进了（否则每次打开都会重跑迁移）；
//  2. 用户数据与自建表都在（迁移不许 drop/recreate 用户看得见的东西）；
//  3. 对象集合与空库建出来的**逐一对齐**（曾经真出过：`session_vectors` 表在真库里不存在，
//     而 pro 档英文召回完全依赖它 —— 迁移链只升级已有对象，schema.sql 后来新增的对象没人补）。
func TestUpgradeFromReleasedV8(t *testing.T) {
	assertUpgradeOK(t, upgradeFromV8(t))
}

// TestUpgradeFromReleasedV13 v0.1.0（刚发布的那个）库 → v14：同一套三道断言。
//
// 为什么不靠那条 v8 长链包打天下：用户手上现在拿的就是 v0.1.0 的库，第一个遇见 v14 的就是它；
// v8 → v14 一次跳 6 版是“开发者的路径”，不是“用户的路径”。
func TestUpgradeFromReleasedV13(t *testing.T) {
	assertUpgradeOK(t, upgradeFromRelease(t, releasedV13Schema, releasedV13))
}

// assertUpgradeOK 升级后的三道断言（两个起点共用）。
func assertUpgradeOK(t *testing.T, dbPath string) {

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("升级打开失败: %v", err)
	}
	defer db.Close()

	var v int
	if err := db.R().QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != SchemaVersion {
		t.Fatalf("升级后 user_version = %d，期望 %d", v, SchemaVersion)
	}

	var probes int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM meta WHERE key LIKE 'probe_%'`).Scan(&probes); err != nil {
		t.Fatalf("读探针数据: %v", err)
	}
	if probes != 50 {
		t.Fatalf("探针数据剩 %d 行，期望 50", probes)
	}
	var note string
	if err := db.R().QueryRow(`SELECT note FROM user_probe`).Scan(&note); err != nil {
		t.Fatalf("自建表在升级后丢了: %v", err)
	}
	if note != "发给用户的数据" {
		t.Fatalf("自建表数据变了：%q", note)
	}

	miss, err := db.MissingObjects()
	if err != nil {
		t.Fatal(err)
	}
	if len(miss) > 0 {
		t.Fatalf("升级后仍缺 %d 个对象（应收敛到 0）：%v", len(miss), miss)
	}
	assertSameObjects(t, dbPath)
}

// TestUpgradeV14KeepsDocFTSSearchable 升级后 `doc find` 必须还能搜到旧段落。
//
// 守的是 v14 最危险的那一步：doc_chunks_fts 加列只能 DROP + CREATE，
// 而外容表的索引不在 doc_chunks 里 —— 漏了 `rebuild` 就是“表在、索引空”，
// `doc find` 一个字也搜不到，而对象对齐/版本号/数据都在（完全静默）。
// 这正是 v13 那次 `session_vectors` 丢失的同一个病，所以它得有自己的用例。
func TestUpgradeV14KeepsDocFTSSearchable(t *testing.T) {
	dbPath := upgradeFromRelease(t, releasedV13Schema, releasedV13)
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	// 用 ASCII token 当被检串：不依赖 Bigrams 的 CJK 预切（那是另一层）。
	if _, err := raw.Exec(`INSERT INTO docs(root, rel, lang, bytes, mtime, updated_at)
		VALUES('/repo', 'docs/sandboxguard.md', 'md', 42, 1, 1)`); err != nil {
		t.Fatalf("写 docs: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO doc_chunks(doc_id, line_from, line_to, text, text_bigram, built_at)
		VALUES((SELECT id FROM docs WHERE rel='docs/sandboxguard.md'), 1, 2, 'sandboxguard 是升级前建的段', '', 1)`); err != nil {
		t.Fatalf("写 doc_chunks: %v", err)
	}
	raw.Close()

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("升级打开失败: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM doc_chunks_fts WHERE doc_chunks_fts MATCH 'sandboxguard'`).Scan(&n); err != nil {
		t.Fatalf("升级后 FTS 查询报错: %v", err)
	}
	if n != 1 {
		t.Fatalf("升级后 FTS 命中 %d 条，期望 1（FTS 重建后忘了 rebuild？）", n)
	}
	// 迁移只加结构、不改数据：旧行的 heading/text_rel 是空的，得等下一次 doc index
	var heading, textRel, text string
	if err := db.R().QueryRow(`SELECT heading, text_rel, text FROM doc_chunks`).Scan(&heading, &textRel, &text); err != nil {
		t.Fatal(err)
	}
	if heading != "" || textRel != "" {
		t.Fatalf("迁移不该改数据：heading=%q text_rel=%q", heading, textRel)
	}
	if text != "sandboxguard 是升级前建的段" {
		t.Fatalf("旧段落正文被改了：%q", text)
	}
}

// assertSameObjects 升级库的对象集合必须与空库建出来的完全一致。
//
// 比对的是 (type, name) 而不是建表语句：SQLite 会把 `CREATE TABLE x` 原文存下来，
// 同义写法（列顺序、换行）不该算漂移；集合不一致就一定有事（缺对象 / 多出没人读的死表）。
//
// 唯一放行的多出项是 fixture 里那张 `user_probe`（用户自建表，见 upgradeFromV8 的用意）。
func assertSameObjects(t *testing.T, upgraded string) {
	t.Helper()
	freshPath := filepath.Join(t.TempDir(), "fresh.db")
	fresh, err := Open(freshPath)
	if err != nil {
		t.Fatal(err)
	}
	fresh.Close()

	want := objectSet(t, freshPath)
	got := objectSet(t, upgraded)
	var missing, extra []string
	for k := range want {
		if !got[k] {
			missing = append(missing, k)
		}
	}
	for k := range got {
		if !want[k] && k != "table|user_probe" {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("升级库与空库的对象集合不一致\n  升级库缺: %v\n  升级库多: %v", missing, extra)
	}
}

func objectSet(t *testing.T, path string) map[string]bool {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT type, name FROM sqlite_master
		WHERE name NOT LIKE 'sqlite\_%' ESCAPE '\' AND sql IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			t.Fatal(err)
		}
		out[typ+"|"+name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPreMigrationBackupIsPreMigration 快照必须发生在迁移**之前**，且只留最近几份。
//
// 这条测的是备份本身而不是升级：出问题时用户要能拿回"升级前那一刻"的库，
// 所以快照得自带旧版本号（拿它替换回去，旧二进制照样能开）。
func TestPreMigrationBackupIsPreMigration(t *testing.T) {
	dbPath := upgradeFromV8(t)
	dir := filepath.Join(filepath.Dir(dbPath), ".backups")

	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	defer raw.Close()
	for i := 0; i < 3; i++ {
		if _, err := preMigrationBackup(raw, dbPath, releasedV8); err != nil {
			t.Fatalf("第 %d 次快照: %v", i+1, err)
		}
	}

	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读备份目录: %v", err)
	}
	var snaps []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), preMigrationBackupPrefix) && strings.HasSuffix(e.Name(), ".db") {
			snaps = append(snaps, e.Name())
		}
	}
	if len(snaps) != preMigrationKeep {
		t.Fatalf("快照保留了 %d 份（期望 %d）：%v", len(snaps), preMigrationKeep, snaps)
	}

	snap := filepath.Join(dir, snaps[0])
	got := objectSet(t, snap)
	if got["table|facts"] || got["table|deep_cache"] {
		t.Fatalf("快照里已经有新版的表：它不是迁移前的库（%s）", snaps[0])
	}
	snapDB, err := sql.Open("sqlite", "file:"+snap)
	if err != nil {
		t.Fatal(err)
	}
	defer snapDB.Close()
	var v int
	if err := snapDB.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != releasedV8 {
		t.Fatalf("快照的 user_version = %d，期望 %d（旧二进制要能直接打开它）", v, releasedV8)
	}
}

// TestMigrationScriptsReplaySafe 每个迁移脚本都要能重跑。
//
// 为什么守着这条：ensureSchema 的循环按本地变量推进，脚本里的 `PRAGMA user_version` 是最后一句。
// 中途失败（磁盘满、进程被杀）时版本号没推进，**下次打开会从头再跑一遍**——
// 脚本不是幂等的，这一步就是"第二次升级把库改坏"。
func TestMigrationScriptsReplaySafe(t *testing.T) {
	// 必须**按顺序链式**跑：v12 的脚本依赖 v11 建的 facts 表，单独跑在 v8 库上必然失败。
	// 每个脚本连跑两次 —— 中途失败时 user_version 没推进，下次打开会从头再跑一遍。
	path := upgradeFromV8(t)
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	for v := releasedV8; v < SchemaVersion; v++ {
		stmt := MigrationSQL(v)
		if stmt == "" {
			t.Fatalf("v%d → v%d 缺迁移脚本", v, v+1)
		}
		// 与 ensureSchema 同样的前置：Go 侧的幂等加列必须先跑（db_chunks.heading/text_rel 从 v14 起被 FTS 引用）
		if err := ensureColumnSteps(raw, v+1); err != nil {
			t.Fatalf("v%d 前置补列: %v", v+1, err)
		}
		for i := 0; i < 2; i++ {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("v%d → v%d 第 %d 次执行失败（脚本不幂等）: %v", v, v+1, i+1, err)
			}
		}
	}
}
