package main

import (
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestMaintainSpawnSkippedOnNewerSchema "库比二进制新"时绝不 spawn 维护（否则会拿错的 schema 写库）。
//
// 守的是 2026-11-26 的事故：旧二进制（schema v8）在每轮 inject 时被 spawn 起来做维护，
// 迁移链把库升到 v8、删掉 session_vectors，pro 档召回从 43/51/54 掉到 7/14/20。
func TestMaintainSpawnSkippedOnNewerSchema(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	if v := dbSchemaVersion(db); v != 99 {
		t.Fatalf("应读到 99，得到 %d", v)
	}
	// 让 Due() 认为"该跑了"，再看 maybeSpawnMaintain 会不会拉起子进程
	if err := db.MetaSet("maint_last_at", "1"); err != nil {
		t.Fatal(err)
	}
	before := maintProbeAt(t, db)
	maybeSpawnMaintain(db, dbPath)
	if after := maintProbeAt(t, db); after != before {
		t.Fatalf("库比二进制新时不该写 maint_probe_at（说明已经往 spawn 走了）")
	}
	db.Close()
}

func maintProbeAt(t *testing.T, db *store.DB) string {
	t.Helper()
	v, _ := db.MetaGet("maint_probe_at")
	return v
}

// TestDoctorReportsBinaryMismatch doctor 要能说出"库版本更高"和"PATH 里的 mnemo 不是这个"。
func TestDoctorReportsBinaryMismatch(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	out, _ := runCLI(t, "doctor", "--db", dbPath)
	if !strings.Contains(out, "schema 版本 99") || !strings.Contains(out, "db compact") {
		t.Fatalf("doctor 应报库版本更高并给命令：\n%s", out)
	}
}
