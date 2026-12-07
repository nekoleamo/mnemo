package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestBenchSchedule 定期评测的登记、校验与"该不该跑"。
//
// 为什么不测"真的起了子进程"：测试里 os.Executable() 是测试二进制，起不动 CLI。
// 所以把"该不该跑"（evalDue）与"怎么跑"（spawnSelf）分开，前者在这里钉死。
func TestBenchSchedule(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "set.jsonl")
	if err := os.WriteFile(set, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 没登记：不该跑
	if due := evalDue(db); len(due) != 0 {
		t.Fatalf("没登记就不该跑：%v", due)
	}

	// 登记一个不存在的文件：命令要报错（维护进程 cwd 不同，路径写错很常见）
	if out, err := runCLI(t, "bench", "schedule", "--db", dbPath, "--set", filepath.Join(dir, "nope.jsonl")); err == nil {
		t.Fatalf("不存在的评测集应报错：\n%s", out)
	}
	// 正常登记 → 从没跑过 → 该跑
	out, err := runCLI(t, "bench", "schedule", "--db", dbPath, "--set", set, "--days", "3")
	if err != nil {
		t.Fatalf("schedule: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已登记") {
		t.Fatalf("应报登记成功：\n%s", out)
	}
	due := evalDue(db)
	if len(due) != 1 || due[0] != set {
		t.Fatalf("登记后应立即到期（且只这一套）：%v", due)
	}

	// 刚跑过 → 不到期
	if err := db.SaveBenchResults(set, "base", "", []store.BenchResult{{Set: set, Kind: "合计", N: 1}}, 1, store.BenchProvenance{Version: "test-build", Commit: "test"}); err != nil {
		t.Fatal(err)
	}
	if due := evalDue(db); len(due) != 0 {
		t.Fatalf("刚落库的评测不该再跑：%v", due)
	}

	// 把落库时间改老 → 到期
	if _, err := db.W().Exec(`UPDATE bench_results SET created_at = ?1`, time.Now().Add(-5*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if due := evalDue(db); len(due) != 1 {
		t.Fatalf("超过间隔应到期（拿到 %v）", due)
	}

	// --off 取消
	if out, err := runCLI(t, "bench", "schedule", "--db", dbPath, "--off"); err != nil {
		t.Fatalf("off: %v\n%s", err, out)
	}
	if due := evalDue(db); len(due) != 0 {
		t.Fatal("取消后不该跑")
	}
	_ = json.Marshal
}
