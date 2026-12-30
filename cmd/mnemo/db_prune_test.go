package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestDBPruneNeedsYes 有损操作必须显式 --yes：没有它一行都不许删。
//
// 守的是 2026-11-26 的一次真实误伤：改了代码但用的是**旧构建**跑去验证，旧构建没有这道门，
// 真库上 18942 行外置正文被删（后来从备份回灌）。所以门必须由命令本身把住，
// 不能靠"我记得先 --dry"。
func TestDBPruneNeedsYes(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 造一条老事件 + 超长正文 → 外置
	if err := db.UpsertSource(store.Source{ID: "pi", Kind: "jsonl", Root: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession(store.SessionRow{ID: "s-old", SourceID: "pi", Harness: "pi", StartedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", store.InlineMax+200)
	if _, err := db.InsertEvents([]store.EventRow{{SessionID: "s-old", TurnIdx: 1, TS: 1000,
		Role: "tool", Kind: "tool_result", Text: big}}); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM event_blobs`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if before == 0 {
		t.Fatal("前提没造好：应有 1 行外置正文")
	}

	// ① 不给 --yes：必须报错且一行不删
	if out, err := runCLI(t, "db", "prune", "--db", dbPath, "--blobs-older", "1"); err == nil {
		t.Fatalf("没有 --yes 应拒绝执行：\n%s", out)
	}
	db2, _ := store.Open(dbPath)
	var after int
	_ = db2.R().QueryRow(`SELECT COUNT(*) FROM event_blobs`).Scan(&after)
	db2.Close()
	if after != before {
		t.Fatalf("没有 --yes 就删了数据：%d → %d", before, after)
	}

	// ② --dry 也不删
	if _, err := runCLI(t, "db", "prune", "--db", dbPath, "--blobs-older", "1", "--dry"); err != nil {
		t.Fatalf("--dry 不该失败：%v", err)
	}
	db3, _ := store.Open(dbPath)
	_ = db3.R().QueryRow(`SELECT COUNT(*) FROM event_blobs`).Scan(&after)
	db3.Close()
	if after != before {
		t.Fatalf("--dry 删了数据：%d → %d", before, after)
	}

	// ③ --yes 才真删
	if out, err := runCLI(t, "db", "prune", "--db", dbPath, "--blobs-older", "1", "--yes"); err != nil {
		t.Fatalf("--yes 应能执行：%v\n%s", err, out)
	}
	db4, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db4.R().QueryRow(`SELECT COUNT(*) FROM event_blobs`).Scan(&after); err != nil {
		db4.Close()
		t.Fatalf("查询 event_blobs 失败（断言不能吞掉 err）：%v", err)
	}
	db4.Close()
	if after != 0 {
		t.Fatalf("--yes 应删掉那 1 行，剩 %d", after)
	}
	_ = os.Remove(filepath.Join(filepath.Dir(dbPath), "unused"))
}
