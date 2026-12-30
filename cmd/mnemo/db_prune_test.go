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
	db2 := openTestDB(t, dbPath)
	after := countBlobs(t, db2)
	db2.Close()
	if after != before {
		t.Fatalf("没有 --yes 就删了数据：%d → %d", before, after)
	}

	// ② --dry 也不删
	if _, err := runCLI(t, "db", "prune", "--db", dbPath, "--blobs-older", "1", "--dry"); err != nil {
		t.Fatalf("--dry 不该失败：%v", err)
	}
	db3 := openTestDB(t, dbPath)
	after = countBlobs(t, db3)
	db3.Close()
	if after != before {
		t.Fatalf("--dry 删了数据：%d → %d", before, after)
	}

	// ③ --yes 才真删
	if out, err := runCLI(t, "db", "prune", "--db", dbPath, "--blobs-older", "1", "--yes"); err != nil {
		t.Fatalf("--yes 应能执行：%v\n%s", err, out)
	}
	db4 := openTestDB(t, dbPath)
	after = countBlobs(t, db4)
	db4.Close()
	if after != 0 {
		t.Fatalf("--yes 应删掉那 1 行，剩 %d", after)
	}
	_ = os.Remove(filepath.Join(filepath.Dir(dbPath), "unused"))
}

// openTestDB 打开临时库：err 必须当场失败，不能 `db, _ := store.Open(...)` ——
// 吞掉 err 的断言会变成静默假通过（2026-12-30 审查）。
func openTestDB(t *testing.T, path string) *store.DB {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("打开库 %s 失败：%v", path, err)
	}
	return db
}

// countBlobs 数外置正文行数；Scan 的 err 同样不许吞（吞了 after 就永远是 0）。
func countBlobs(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM event_blobs`).Scan(&n); err != nil {
		t.Fatalf("查询 event_blobs 失败（断言不能吞掉 err）：%v", err)
	}
	return n
}

// TestDoctorCapKillNotMisattributedToBase 被能力总开关 `MNEMO_CAP_<KEY>=0` 关掉的能力
// 不能被归因成「base 档」：那样用户切到 pro 也是一场空（2026-12-30 审查）。
//
// 钉三处用户可见输出：derivedGapCheck 的会话向量行、checkEmbedLayer 的 embedding 行、
// checkRerankLayer 的重排行。测试放在本文件是因为审查卡 scope 只含它。
func TestDoctorCapKillNotMisattributedToBase(t *testing.T) {
	t.Setenv("MNEMO_TIER", "")
	t.Setenv("MNEMO_EMBED_URL", "")
	t.Setenv("MNEMO_EMBED_MODEL", "")
	dbPath, _ := fixtureDB(t)
	// 先切 pro 档（带假 embedding 探活服务）：被总开关关掉后必须仍说「被总开关关掉」，
	// 而不是退回「base 档不调模型」。
	db := openTestDB(t, dbPath)
	setProVectorTier(t, db, "Qwen3-Embedding-0.6B")
	db.Close()

	t.Setenv("MNEMO_CAP_VECTOR_EMBED", "0")
	t.Setenv("MNEMO_CAP_RERANK_LOCAL", "0")
	t.Setenv("MNEMO_RERANK_REMOTE", "")
	t.Setenv("MNEMO_RERANK_URL", "http://127.0.0.1:9")
	out, _ := runCLI(t, "doctor", "--db", dbPath)
	for _, want := range []string{
		"会话向量 未启用：vector-embed 被 MNEMO_CAP_VECTOR_EMBED 关闭：切到 pro 档也不会生效",
		"· vector-embed 被 MNEMO_CAP_VECTOR_EMBED 关闭：切到 pro 档也不会生效",
		"rerank-local 被 MNEMO_CAP_RERANK_LOCAL 关闭：切到 pro 档也不会生效",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("被总开关关掉时应指明开关（不能归因 base 档），缺 %q：\n%s", want, out)
		}
	}
	for _, bad := range []string{
		"会话向量 未启用（base 档不调模型",
		"但档位是 base：重排通道不生效",
	} {
		if strings.Contains(out, bad) {
			t.Fatalf("能力是被总开关关掉的，不该归因 base 档 %q：\n%s", bad, out)
		}
	}
}
