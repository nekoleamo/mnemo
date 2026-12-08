package main

import (
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// `model ls --format md --from-bench`：实测列改用本机真实跑过的成绩。
//
// 为什么需要这个开关：能力表里的 Evidence 是"当时那次实验"的快照；本机重跑过之后
// 两边的数会不一样，看文档的人会被旧数误导。文档那张表仍由 Evidence 生成（可复现），
// 本机视角用这个开关，两者都不丢。

func TestModelLsFromBench(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 没有成绩时要说清怎么办，而不是静默回落到旧数
	out, err := runCLI(t, "model", "ls", "--db", dbPath, "--format", "md", "--from-bench")
	if err == nil || !strings.Contains(err.Error(), "db backup") || !strings.Contains(err.Error(), "bench eval") {
		t.Fatalf("没有成绩时应提示先跑 bench：%v\n%s", err, out)
	}

	// 造一次 paraphrase-60 的两档成绩
	if err := db.SaveBenchResults("bench/golden/paraphrase-60.jsonl", "base", "", []store.BenchResult{
		{N: 28, Hit1: 5, Hit3: 13, Hit8: 18},
	}, 600, store.BenchProvenance{Version: "test-build", Commit: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("bench/golden/paraphrase-60.jsonl", "pro", "", []store.BenchResult{
		{N: 28, Hit1: 10, Hit3: 21, Hit8: 27},
	}, 600, store.BenchProvenance{Version: "test-build", Commit: "test"}); err != nil {
		t.Fatal(err)
	}

	out, err = runCLI(t, "model", "ls", "--db", dbPath, "--format", "md", "--from-bench")
	if err != nil {
		t.Fatalf("--from-bench: %v\n%s", err, out)
	}
	if !strings.Contains(out, "5/13/18 → **10/21/27**") {
		t.Fatalf("实测列应换成本机成绩：\n%s", out)
	}
	if !strings.Contains(out, "n=28") {
		t.Fatalf("分母也要跟着换：\n%s", out)
	}

	// 不加开关时仍是档案里的 Evidence（可复现，文档靠它生成）
	plain, err := runCLI(t, "model", "ls", "--db", dbPath, "--format", "md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plain, "12/21/34 → **17/42/51**") {
		t.Fatalf("默认输出应保持 Evidence 原值：\n%s", plain)
	}
}
