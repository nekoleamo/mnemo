package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestRecallAsOfMatchesFactLsAt P5：recall --as-of 与 fact ls --at 共用同一套时间口径：
//   - 日期格式一致（2006-01-02 / 2006-01 / RFC3339 / Nd）
//   - 切换时刻前后：as-of 之前看不到后来出现的会话，之后能看到
func TestRecallAsOfMatchesFactLsAt(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	const q = "沙箱里跑构建脚本总失败"
	hitsAt := func(asOf string) int {
		t.Helper()
		out, err := runCLI(t, "recall", q, "--db", dbPath, "--json", "--as-of", asOf)
		if err != nil {
			t.Fatalf("recall --as-of %s: %v\n%s", asOf, err, out)
		}
		var got struct {
			Hits []map[string]any `json:"hits"`
		}
		start := strings.Index(out, "{")
		if start < 0 {
			t.Fatalf("recall --json 没输出 JSON：\n%s", out)
		}
		if err := json.Unmarshal([]byte(out[start:]), &got); err != nil {
			t.Fatalf("解析 recall --json: %v\n%s", err, out)
		}
		return len(got.Hits)
	}
	if n := hitsAt("2020-01-01"); n != 0 {
		t.Fatalf("as-of=2020 应看不到 fixture 会话（fixture 在 2026-09），得到 %d 条", n)
	}
	if n := hitsAt("2030-01-01"); n == 0 {
		t.Fatal("as-of=2030 应能看到 fixture 会话")
	}
	// 插一条 2026-09-15 才成立的事实：月份写法「2026-09」必须按月口径（取月末）
	// 才看得到它；按月初（2026-09-01）解析会漏掉。
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	midMonth := time.Date(2026, 9, 15, 12, 0, 0, 0, time.Local).UnixMilli()
	if _, _, _, err := db.UpsertFacts([]store.Fact{{
		Project: "proj", Subject: "构建沙箱", SubjectRaw: "构建沙箱",
		Claim: "构建走 tools/sandbox.sh 沙箱", ValidAt: midMonth,
	}}); err != nil {
		t.Fatalf("插入事实：%v", err)
	}
	factLs := func(at string) string {
		t.Helper()
		out, err := runCLI(t, "fact", "ls", "--db", dbPath, "--at", at)
		if err != nil {
			t.Fatalf("fact ls --at %s: %v\n%s", at, err, out)
		}
		return out
	}
	if out := factLs("2026-09"); !strings.Contains(out, "构建走 tools/sandbox.sh 沙箱") {
		t.Fatalf("fact ls --at 2026-09 应按月末口径看到 9/15 才成立的事实：\n%s", out)
	}
	if out := factLs("2026-08"); strings.Contains(out, "构建走 tools/sandbox.sh 沙箱") {
		t.Fatalf("fact ls --at 2026-08 不该看到 9/15 才成立的事实：\n%s", out)
	}
	// 与 fact ls --at 同一套月份口径（取月末）：月份写法与月内日期命中数一致
	if n := hitsAt("2026-09"); n == 0 {
		t.Fatal("recall --as-of 2026-09 应命中 fixture 会话（fixture 在 2026-09-10）")
	} else if n != hitsAt("2026-09-15") || n != hitsAt("2026-09-30") {
		t.Fatalf("recall --as-of 2026-09 应等价于月末 2026-09-30（也与月内 2026-09-15 一致）：09=%d 09-15=%d 09-30=%d",
			n, hitsAt("2026-09-15"), hitsAt("2026-09-30"))
	}
	if n := hitsAt("2026-08"); n != 0 {
		t.Fatalf("as-of=2026-08 应看不到 9/10 的 fixture 会话，得到 %d 条", n)
	}
	// 非法值两边都报错（不是静默按 0 处理）
	if _, err := runCLI(t, "recall", q, "--db", dbPath, "--as-of", "不是时间"); err == nil {
		t.Fatal("非法 --as-of 应报错")
	}
}

// TestRecallTemporalRerankDefaultOff 时间方向重排默认关闭：
// 不带旋钮时带时间词的查询顺序与不带时间词时一致（八套/在册集无回归的前提）。
func TestRecallTemporalRerankDefaultOff(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	t.Setenv("MNEMO_TEMPORAL_RERANK", "")
	outA, err := runCLI(t, "recall", "最早 沙箱里跑构建脚本总失败", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, outA)
	}
	outB, err := runCLI(t, "recall", "最近 沙箱里跑构建脚本总失败", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("recall: %v\n%s", err, outB)
	}
	// 只要求命令正常执行、默认不引入错误；顺序是否变化由 retrieve 单测钉住
	if !strings.Contains(outA, "{") || !strings.Contains(outB, "{") {
		t.Fatalf("recall --json 输出异常：\n%s\n%s", outA, outB)
	}
}
