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

// upgradeFromV8 造一个"发布版 v8 库"：应用历史 schema.sql，写几行用户数据，再塞一张
// 升级过程完全不认识的自建表（用户/第三方插件写进去的东西，迁移不该碰）。
func upgradeFromV8(t *testing.T) (dbPath string) {
	t.Helper()
	fix, err := os.ReadFile(releasedV8Schema)
	if err != nil {
		t.Fatalf("读 %s: %v", releasedV8Schema, err)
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
		t.Fatalf("应用 v%d 历史 schema: %v", releasedV8, err)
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
	if v != releasedV8 {
		t.Fatalf("fixture 的 user_version = %d，期望 %d（改了历史 schema 就得一起改这个常量）", v, releasedV8)
	}
	return dbPath
}

// TestUpgradeFromReleasedV8 发布版 v8 库 → 最新版：数据在、对象齐、和全新库一模一样。
//
// 三条断言对应三种真实事故：
//  1. 版本号推进了（否则每次打开都会重跑迁移）；
//  2. 用户数据与自建表都在（迁移不许 drop/recreate 用户看得见的东西）；
//  3. 对象集合与空库建出来的**逐一对齐**（曾经真出过：`session_vectors` 表在真库里不存在，
//     而 pro 档英文召回完全依赖它 —— 迁移链只升级已有对象，schema.sql 后来新增的对象没人补）。
func TestUpgradeFromReleasedV8(t *testing.T) {
	dbPath := upgradeFromV8(t)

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
		// 与 ensureSchema 同样的前置：加列在 Go 里，要先补上（v12 起）
		if err := ensureV12Columns(raw); err != nil {
			t.Fatalf("v%d 前置补列: %v", v+1, err)
		}
		for i := 0; i < 2; i++ {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("v%d → v%d 第 %d 次执行失败（脚本不幂等）: %v", v, v+1, i+1, err)
			}
		}
	}
}
