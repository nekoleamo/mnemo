package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestPruneBenchSnapshotsKeepsOtherFamilyAndReferenced 清理有两条硬边界（2026-12-08 审查 high）：
//
//  1. 只碰自己的文件名族 `bench-auto-*.db`（**不以 mnemo- 开头**）：周任务的清理是
//     `find -name 'mnemo-*.db' -mtime +7`，只要名字落进那个 glob，被引用的快照过 7 天
//     照样会被它删掉（第一版用 `mnemo-auto-` 就踩了这条）。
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
	a1 := mk("bench-auto-20261208-100000-1.db")
	a2 := mk("bench-auto-20261208-110000-1.db") // 被活库引用的旧快照
	a3 := mk("bench-auto-20261208-120000-1.db")
	a4 := mk("bench-auto-20261208-130000-1.db")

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

// TestAutoBenchReportKeepsWarnings quiet 过滤不能把"这组数可不可信"的依据一起丢掉。
//
// 2026-12-08 审查：auto 不再给 sweep 传 --quiet，子命令的 ⚠ 行都进了 buf，却被
// 「只留合计/失败」的白名单过滤掉 —— 机器忙、重排被拦/降级的警告进不了后台日志，
// 而 maintain 走的正是 --quiet。
func TestAutoBenchReportKeepsWarnings(t *testing.T) {
	buf := strings.Join([]string{
		"needles-950.jsonl        | **合计** | 688 | 627 | 638 | 640 |",
		"⚠ 机器负载 1 分钟负载 9.00 / 8 核 = 1.12（这组数字请只与同样负载下跑的比）",
		"⚠ 重排降级 12 次（服务超时/不可用 → 放行原顺序）：本组数字等于“关重排”",
		"跳过 23 条已标注 label_issue 的条目（真值本身有问题，不进分母）",
		"  · 漏召归因（只统计没进前 8 的条目）：beyond_k=9",
		"paraphrase-60.jsonl      | **合计** | 28 | 5 | 12 | 14 |",
	}, "\n")
	got := autoBenchReport(buf, true)
	for _, want := range []string{"机器负载", "重排降级", "label_issue", "needles-950", "paraphrase-60"} {
		if !strings.Contains(got, want) {
			t.Fatalf("quiet 过滤丢了 %q：\n%s", want, got)
		}
	}
	if strings.Contains(got, "漏召归因") {
		t.Fatalf("明细行该被过滤掉：\n%s", got)
	}
	// 非 quiet：原样输出
	if autoBenchReport(buf, false) != buf {
		t.Fatal("非 quiet 应原样输出")
	}
}
