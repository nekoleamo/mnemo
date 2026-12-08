package store

import (
	"path/filepath"
	"testing"
)

// TestBenchResultsPersistRerank v23：重排口径（在/不在 + 降级次数）随成绩行落库并能读回。
//
// 为什么要有这两列（纪律③）：重排是纯重排器（只动 @1 不动 @8），而它开没开、服务忙时
// 整批降级了几次，以前只有环境变量里有 —— 事后看库只能猜。2026-12-01 实测 paraphrase
// 从 23/25/27 掉到 20/24/27 就是降级，不是算法变差。
func TestBenchResultsPersistRerank(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	err = db.SaveBenchResults("/tmp/needles-950.jsonl", "pro", "", []BenchResult{
		{Kind: "合计", N: 10, Hit1: 5, Hit3: 8, Hit8: 9},
	}, 100, BenchProvenance{Version: "v9", Commit: "abc", Rerank: "on-local", RerankDegraded: 3})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("应有 1 行：%+v", rows)
	}
	if rows[0].Rerank != "on-local" || rows[0].RerankDegraded != 3 {
		t.Fatalf("重排口径没读回：state=%q degraded=%d", rows[0].Rerank, rows[0].RerankDegraded)
	}

	// 旧行（没记过重排）保持空串，不能倒推成 off
	if err := db.SaveBenchResults("/tmp/notes-20.jsonl", "base", "", []BenchResult{
		{Kind: "合计", N: 20, Hit1: 8, Hit3: 10, Hit8: 10},
	}, 100, BenchProvenance{Version: "v9", Commit: "abc"}); err != nil {
		t.Fatal(err)
	}
	rows, err = db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if filepath.Base(r.Set) == "notes-20.jsonl" && r.Rerank != "" {
			t.Fatalf("没记过重排的行应为空串（不可归因），拿到 %q", r.Rerank)
		}
	}
}
