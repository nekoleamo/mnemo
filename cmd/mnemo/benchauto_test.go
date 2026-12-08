package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestPruneBenchSnapshotsKeepsOtherFamilyAndReferenced 清理有两条硬边界（2026-12-08 审查 high）：
//
//  1. 只碰自己的文件名族 `mnemo-auto-*.db`。周任务的恢复点与 docs/实测与基线.md 引用的
//     证据快照是 `mnemo-*.db` 那一族（按 mtime 7 天清）—— 同族按份数删会把它们连
//     .snapshot 一起删掉，而界面上点一次「跑一次评测」就会触发。
//  2. 被 bench_results 引用的快照一律不删：db_snapshot 指着它，删了地板行就指向空气。
func TestPruneBenchSnapshotsKeepsOtherFamilyAndReferenced(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p+".snapshot", []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	weekly := mk("mnemo-20261201-000000-1.db") // 周任务族：不是我们该动的
	a1 := mk("mnemo-auto-20261208-100000-1.db")
	a2 := mk("mnemo-auto-20261208-110000-1.db") // 被活库引用的旧快照
	a3 := mk("mnemo-auto-20261208-120000-1.db")
	a4 := mk("mnemo-auto-20261208-130000-1.db")

	// 活库引用 a2（正常情况：成绩行的 db_snapshot 就指着它）
	livePath := filepath.Join(dir, "live.db")
	db, err := store.Open(livePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("/x/n.jsonl", "base", "", []store.BenchResult{
		{Kind: "合计", N: 1},
	}, 1, store.BenchProvenance{Version: "v9", Commit: "abc", Snapshot: a2}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	pruneBenchSnapshots(dir, 2, a4, livePath)

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	for _, p := range []string{weekly, weekly + ".snapshot", a2, a2 + ".snapshot", a3, a4} {
		if !exists(p) {
			t.Fatalf("不该删：%s", filepath.Base(p))
		}
	}
	for _, p := range []string{a1, a1 + ".snapshot"} {
		if exists(p) {
			t.Fatalf("最旧且未被引用，应被清掉：%s", filepath.Base(p))
		}
	}
}
