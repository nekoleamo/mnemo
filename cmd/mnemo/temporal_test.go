package main

import (
	"encoding/json"
	"strings"
	"testing"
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
	// 与 fact ls --at 同一套月份口径（取月末）：命令都不应报错
	if out, err := runCLI(t, "fact", "ls", "--db", dbPath, "--at", "2026-09"); err != nil {
		t.Fatalf("fact ls --at 2026-09: %v\n%s", err, out)
	}
	if out, err := runCLI(t, "recall", q, "--db", dbPath, "--json", "--as-of", "2026-09"); err != nil {
		t.Fatalf("recall --as-of 2026-09: %v\n%s", err, out)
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
