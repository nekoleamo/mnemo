package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// TestSchemaApplies 验收：SchemaSQL 能在空库上建出全部表，并写上 schema_version=1。
func TestSchemaApplies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mnemo.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(SchemaSQL()); err != nil {
		t.Fatalf("应用 schema 失败: %v", err)
	}

	var userVersion int
	if err := db.QueryRow("PRAGMA user_version").Scan(&userVersion); err != nil {
		t.Fatal(err)
	}
	if userVersion != SchemaVersion {
		t.Fatalf("user_version = %d, 期望 %d", userVersion, SchemaVersion)
	}

	var tier string
	if err := db.QueryRow("SELECT value FROM meta WHERE key='tier'").Scan(&tier); err != nil {
		t.Fatal(err)
	}
	if tier != "base" {
		t.Fatalf("tier = %q, 期望 base", tier)
	}

	// 三张 FTS 表必须都在：unicode61 / trigram / cjk-bigram
	for _, name := range []string{"events_fts", "events_trgm", "events_cjk", "notes_fts"} {
		var n int
		err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name=?", name).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("缺表: %s", name)
		}
	}
}

// TestOpenDoesNotSnapshotWhenCurrent 打开**不需要迁移**的库不该做快照。
//
// 2026-11-29 真库上抓到的：ensureSchema 里那句 `preMigrationBackup` 是不加判断调的，
// 于是每次写路径打开（recall / note ls / fact build / bench eval…）都对整库做一次
// `VACUUM INTO` —— 879 MB 的库每次多 ~1.6 s，并写出 879 MB 新备份、删掉旧的。
// 注释写的是"只有版本号确实要变时才快照"，代码没照做。
func TestOpenDoesNotSnapshotWhenCurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mnemo.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	bdir := filepath.Join(dir, ".backups")
	_ = os.RemoveAll(bdir) // 建库阶段可能留了一份，清掉再看
	for i := 0; i < 2; i++ {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(bdir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("版本已是最新时不该再写备份（每打开一次就多一个 800MB 级文件）：%d 个", len(entries))
	}
}
