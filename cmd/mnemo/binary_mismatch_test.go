package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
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
	v, err := db.MetaGet("maint_probe_at")
	if err != nil {
		t.Fatalf("读 maint_probe_at 失败（不能吞 err）：%v", err)
	}
	return v
}

// TestDoctorReportsBinaryMismatch doctor 要能说出"库版本更高"。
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
	// 库版本更高是「体检发现问题」，doctor 必须非零退出（不能吞 err，否则输出为空也假通过）。
	out, derr := runCLI(t, "doctor", "--db", dbPath)
	if derr == nil {
		t.Fatalf("库版本高于二进制时 doctor 应非零退出（err=nil）：\n%s", out)
	}
	if !strings.Contains(out, "schema 版本 99") || !strings.Contains(out, "db compact") {
		t.Fatalf("doctor 应报库版本更高并给命令（err=%v）：\n%s", derr, out)
	}
}

// TestDoctorReportsPathBinaryMismatch checkBinaryMismatch 的第二条分支（PATH 里的 mnemo 不是当前这个）。
//
// 为什么必须单独测（2026-12-31 审查 · class=test-coverage-gap）：上一个用例的名字/注释声称
// 覆盖了两条分支，实际只命中「库版本更高」；这条分支删掉或写错也不会有测试红 ——
// 而它正是 2026-11-26 事故的另一半根因（钩子/裸调用走了旧构建）。
func TestDoctorReportsPathBinaryMismatch(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	// 造一个同名的假 mnemo 放 PATH 首位：不是本测试二进制（os.SameFile 为假）。
	binDir := t.TempDir()
	fake := filepath.Join(binDir, "mnemo")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var buf bytes.Buffer
	var warns []string
	warn := func(format string, a ...any) { warns = append(warns, fmt.Sprintf(format, a...)) }
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkBinaryMismatch(&buf, warn, db)

	got := buf.String()
	if !strings.Contains(got, "PATH 里的 mnemo 指向") {
		t.Fatalf("PATH 里的 mnemo 与当前二进制不同时应报出来，实际输出 %q（warns=%v）", got, warns)
	}
	if !strings.Contains(got, fake) {
		t.Fatalf("告警应指明 PATH 里那个 mnemo 的路径 %q，实际 %q", fake, got)
	}
	// 库版本正常时不该跑到「库版本更高」那条分支。
	// 注意：那条分支走的是 warn 通道（schema 版本告警不写 buf），所以必须查 warns，
	// 拿 buf 查是死断言（2026-12-31 审查 · class=test-assertion-weak）。
	for _, w := range warns {
		if strings.Contains(w, "schema 版本") {
			t.Fatalf("库版本正常时不该报 schema 版本漂移，warns=%v", warns)
		}
	}
	if len(warns) != 0 {
		t.Fatalf("库版本正常且只命中 PATH 分支时不该有 warn，实际 %v", warns)
	}
}
