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

// 本文件守住的是**从上一版库升级**：新库建得对（TestSchemaFresh）不等于老库升得对。
//
// 单一 schema 之后（见 schema.go 顶部），升级不再重放历史脚本，靠 ensureColumns 加列 +
// repairSchemaRaw 补缺对象。所以这里守两条：
//  1. 上一版的库升上来之后，**列集合与对象集合都与新建库逐一对齐**；
//  2. 对齐是幂等的（跑两遍与跑一遍结果一致 —— 决定了"中途失败下次重来"安全）。
//
// 每次改 schema 要做的两件事之一：把 testdata/schema_v16_release.sql 换成"改动前的
// schema.sql"（另一件是改 ensureColumns）。忘了加列，这里就是红灯。

// releasedV18Schema 是上一个内部版本（SchemaVersion = 18）的建库脚本原文。
//
// v19 加 notes.source_foreign：区分"来源在别的机器"（跨机同步来的结论，照常召回）
// 与"来源被忘了"（该淘汰）—— 两者在库里长得一样，不记这一位就分不开。
const releasedV18Schema = "testdata/schema_v18_release.sql"

// releasedV18 是 fixture 的版本号。
const releasedV18 = 18

// releasedV17Schema 是上一个内部版本（SchemaVersion = 17）的建库脚本原文。
//
// v18 加了 notes.quote / notes.verified_at：结论层要能核验"这句结论是不是从那句话抽歪的"，
// 老库升上来必须补上这两列（空引文 = 未核验，这是事实不是缺陷）。
const releasedV17Schema = "testdata/schema_v17_release.sql"

// releasedV17 是 fixture 的版本号（改了 fixture 就得一起改这个常量）。
const releasedV17 = 17

// releasedV16Schema 是上一个内部版本（SchemaVersion = 16）的建库脚本原文。
//
// 取法：`git show <改 schema 前的 commit>:internal/store/schema.sql > testdata/schema_v16_release.sql`。
const releasedV16Schema = "testdata/schema_v16_release.sql"

// releasedV16 是 fixture 的版本号（改了 fixture 就得一起改这个常量）。
const releasedV16 = 16

// upgradeFromRelease 造一个"上一版库"：应用该版本的 schema.sql 原文，写几行用户数据，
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

// TestUpgradeFromReleasedV14 上一版库 → 当前版：数据在、列齐、对象齐、与新建库一模一样。
//
// 三条断言对应三种真实事故：
//  1. 版本号推进了（否则每次打开都会重跑对齐）；
//  2. 用户数据与自建表都在（对齐不许动用户看得见的东西）；
//  3. 列集合与对象集合**逐一对齐**（曾经真出过：`session_vectors` 表在真库里不存在，
//     而 pro 档英文召回完全依赖它 —— 那时是迁移链只升级已有对象、schema.sql 新增的对象没人补）。
func TestUpgradeFromReleasedV14(t *testing.T) {
	assertUpgradeOK(t, upgradeFromRelease(t, releasedV16Schema, releasedV16))
}

// TestUpgradeFromReleasedV18 上一版（v18）→ 当前版：老笔记补上 source_foreign=0（= 本地来源）。
func TestUpgradeFromReleasedV18(t *testing.T) {
	assertUpgradeOK(t, upgradeFromRelease(t, releasedV18Schema, releasedV18))
}

// TestUpgradeFromReleasedV17 上一版（v17）→ 当前版：老笔记补上空引文与新列，其余一模一样。
func TestUpgradeFromReleasedV17(t *testing.T) {
	assertUpgradeOK(t, upgradeFromRelease(t, releasedV17Schema, releasedV17))
}

// assertUpgradeOK 升级后的断言（改 schema 后这是第一道验收）。
func assertUpgradeOK(t *testing.T, dbPath string) {
	t.Helper()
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
	if got, err := db.MetaGet("schema_version"); err != nil {
		t.Fatalf("MetaGet(schema_version): %v", err)
	} else if got != fmt.Sprint(SchemaVersion) {
		t.Fatalf("meta.schema_version = %q，期望 %d", got, SchemaVersion)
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
	assertSameColumns(t, dbPath)
}

// assertSameColumns 升级库每张表的**列集合**必须与新建库一致。
//
// 比对对象/索引抓不到"少了一列"：SQLite 的 ADD COLUMN 不在 sqlite_master 里留痕迹，
// 缺列的库看起来对象齐全、查询时才报 `no such column`。v15 的 ensureColumns 就是
// 给这件事兜底的，所以它必须有自己的断言。
func assertSameColumns(t *testing.T, upgraded string) {
	t.Helper()
	cols := func(path string) map[string]bool {
		raw, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		rows, err := raw.Query(`SELECT m.name || '.' || p.name
			FROM sqlite_master m JOIN pragma_table_info(m.name) p
			WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			out[c] = true
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	freshPath := filepath.Join(t.TempDir(), "fresh.db")
	fresh, err := Open(freshPath)
	if err != nil {
		t.Fatal(err)
	}
	fresh.Close()

	want := cols(freshPath)
	got := cols(upgraded)
	var missing []string
	for c := range want {
		if !got[c] {
			missing = append(missing, c)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("升级后缺 %d 列（ensureColumns 里漏了这一行？）：%v", len(missing), missing)
	}
}

// objectSet 读一个库的全部对象（type|name）。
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

// assertSameObjects 升级库的对象集合必须与空库建出来的完全一致。
//
// 比对的是 (type, name) 而不是建表语句：SQLite 会把 `CREATE TABLE x` 原文存下来，
// 同义写法（列顺序、换行）不该算漂移；集合不一致就一定有事（缺对象 / 多出没人读的死表）。
//
// 唯一放行的多出项是 fixture 里那张 `user_probe`（用户自建表，见 upgradeFromRelease 的用意）。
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
	for o := range want {
		if !got[o] {
			missing = append(missing, o)
		}
	}
	for o := range got {
		if !want[o] && o != "table|user_probe" {
			extra = append(extra, o)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Fatalf("升级后缺对象（schema.sql 新增了但没补建）：%v", missing)
	}
	if len(extra) > 0 {
		t.Fatalf("升级后多出对象（没有人读的死表不该留在 schema.sql 里）：%v", extra)
	}
}

// TestBaselineAlignReplaySafe 对齐要能重跑。
//
// 为什么守着这条：中途失败（磁盘满、进程被杀）时版本号可能没推进，**下次打开会从头再跑一遍**。
// 那一步如果不幂等，就是"第二次升级把库改坏"。
func TestBaselineAlignReplaySafe(t *testing.T) {
	dbPath := upgradeFromRelease(t, releasedV16Schema, releasedV16)
	first := func() map[string]bool {
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("第一次对齐: %v", err)
		}
		db.Close()
		return columnSet(t, dbPath)
	}()
	// 把版本号倒回去，模拟"对齐跑完但版本号没写成功"
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", releasedV16)); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("第二次对齐（重跑加列）: %v", err)
	}
	db.Close()
	second := columnSet(t, dbPath)
	if len(first) != len(second) {
		t.Fatalf("重跑改变了列集合：%d → %d", len(first), len(second))
	}
	for c := range first {
		if !second[c] {
			t.Fatalf("重跑丢了列 %s", c)
		}
	}
}

// columnSet 一个库的全部列（table.column）。
func columnSet(t *testing.T, path string) map[string]bool {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(`SELECT m.name || '.' || p.name
		FROM sqlite_master m JOIN pragma_table_info(m.name) p
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		out[c] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPreMigrationBackupIsPreMigration 快照必须发生在对齐**之前**，且只留最近几份。
//
// 这条测的是备份本身而不是升级：出问题时用户要能拿回"升级前那一刻"的库，
// 所以快照得自带旧版本号（拿它替换回去，旧二进制照样能开）。
func TestPreMigrationBackupIsPreMigration(t *testing.T) {
	dbPath := upgradeFromRelease(t, releasedV16Schema, releasedV16)
	dir := filepath.Join(filepath.Dir(dbPath), ".backups")

	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	defer raw.Close()
	for i := 0; i < preMigrationKeep+1; i++ {
		if _, err := preMigrationBackup(raw, dbPath, releasedV16); err != nil {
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
	// v17 才有的列不该出现在升级前的快照里（v16/v17 都只加列、没加对象，所以查列集合）
	if columnSet(t, snap)["bench_results.project"] {
		t.Fatalf("快照里已经有新版的列：它不是升级前的库（%s）", snaps[0])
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
	if v != releasedV16 {
		t.Fatalf("快照的 user_version = %d，期望 %d（旧二进制要能直接打开它）", v, releasedV16)
	}
}
