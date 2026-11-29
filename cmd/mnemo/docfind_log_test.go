package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestDocFindLogsQuery `doc find` 必须把这次检索记进 query_log（mode='doc'）。
//
// 为什么这条要守着：方案 §1.1 的需求表只有 168 条样本，"文档类需求到底有没有"是 A 线要不要
// 继续投人的**唯一依据**，而 doc find 这一路以前完全没有使用日志 —— 漏记这件事不会报错，
// 只会让两周后的复核表继续是空的。
func TestDocFindLogsQuery(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	doc := filepath.Join(dir, "guide.md")
	body := "# 沙箱\n\n构建一律走 tools/sandbox.sh，不要直跑宿主。\n"
	if err := os.WriteFile(doc, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "doc", "index", dir, "--db", dbPath); err != nil {
		t.Fatalf("doc index: %v\n%s", err, out)
	}
	out, err := runCLI(t, "doc", "find", "沙箱构建", "--db", dbPath)
	if err != nil {
		t.Fatalf("doc find: %v\n%s", err, out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var (
		n, resultN, latency int
		q, project          string
	)
	if err := db.R().QueryRow(`SELECT COALESCE(q,''), COALESCE(project,''), COALESCE(result_n,0),
		COALESCE(latency_ms,0) FROM query_log WHERE mode = 'doc' ORDER BY id DESC LIMIT 1`).
		Scan(&q, &project, &resultN, &latency); err != nil {
		t.Fatalf("query_log 里没有 mode='doc' 的记录（记账漏了？）: %v", err)
	}
	if q != "沙箱构建" {
		t.Fatalf("记下来的问句是 %q，期望 沙箱构建", q)
	}
	if resultN < 1 {
		t.Fatalf("result_n = %d，期望至少 1 条命中", resultN)
	}
	if project != "" {
		t.Fatalf("doc find 不属于任何项目，project 应为空，得到 %q", project)
	}
	if latency < 0 {
		t.Fatalf("latency_ms 不该是负数：%d", latency)
	}
	// 一次检索只记一行（记账不能重复）
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM query_log WHERE mode='doc'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("一次 doc find 应只记 1 行，得到 %d 行", n)
	}
}
