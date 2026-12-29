package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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
	// 非法值两边都报错（不是静默按 0 处理），且错误来自 parseWhen
	if out, err := runCLI(t, "recall", q, "--db", dbPath, "--as-of", "不是时间"); err == nil {
		t.Fatalf("非法 --as-of 应报错：%s", out)
	} else if !strings.Contains(err.Error(), "看不懂的时间") {
		t.Fatalf("错误应来自 parseWhen（看不懂的时间），实际：%v", err)
	}
}

// TestRecallModePathHonorsAsOf --mode 渲染路径也要吃 --as-of：
// 以前 SearchWith 手写 Options 字面量丢了 AsOf，`recall --as-of 2020 --mode recall`
// 静默不过滤（2026-12-29 审查 high）。
func TestRecallModePathHonorsAsOf(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	const q = "沙箱里跑构建脚本总失败"
	hits := func(mode, asOf string) int {
		t.Helper()
		out, err := runCLI(t, "recall", q, "--db", dbPath, "--mode", mode, "--json", "--as-of", asOf)
		if err != nil {
			t.Fatalf("recall --mode %s --as-of %s: %v\n%s", mode, asOf, err, out)
		}
		start := strings.Index(out, "{")
		if start < 0 {
			t.Fatalf("recall --mode %s --json 没输出 JSON：\n%s", mode, out)
		}
		var got struct {
			Hits []map[string]any `json:"hits"`
		}
		if err := json.Unmarshal([]byte(out[start:]), &got); err != nil {
			t.Fatalf("解析 recall --mode %s --json: %v\n%s", mode, err, out)
		}
		return len(got.Hits)
	}
	for _, mode := range []string{"recall", "context", "inject"} {
		if n := hits(mode, "2020-01-01"); n != 0 {
			t.Errorf("recall --mode %s --as-of 2020 不该返回命中（fixture 在 2026-09），得到 %d 条", mode, n)
		}
		if n := hits(mode, "2030-01-01"); n == 0 {
			t.Errorf("recall --mode %s --as-of 2030 应能看到 fixture 会话", mode)
		}
	}
}

// TestRecallTemporalRerankDefaultOff 时间方向重排默认关闭：
// 不带旋钮时带时间词的查询顺序与不带时间词时一致（八套/在册集无回归的前提）。
func TestRecallTemporalRerankDefaultOff(t *testing.T) {
	dbPath, sessionsRoot := fixtureDB(t)
	// 再补一个同项目的会话，让召回命中 ≥2 条，顺序断言才有意义（单条命中下顺序断言是空转）。
	root := filepath.Join(sessionsRoot, "--tmp-proj--")
	second := strings.Replace(cliFixture, "01cli0000-aaaa-bbbb-cccc-dddddddddddd", "02cli0000-aaaa-bbbb-cccc-dddddddddddd", 1)
	second = strings.ReplaceAll(second, "178900000", "178910000")
	if err := os.WriteFile(filepath.Join(root, "2026-09-02T00-00-00-000Z_02cli0000-aaaa-bbbb-cccc-dddddddddddd.jsonl"), []byte(second), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "index", "--db", dbPath, "--source", "pi", "--root", sessionsRoot); err != nil {
		t.Fatalf("index 第二个会话: %v\n%s", err, out)
	}
	t.Setenv("MNEMO_TEMPORAL_RERANK", "")
	hitIDs := func(q string) []string {
		t.Helper()
		out, err := runCLI(t, "recall", q, "--db", dbPath, "--json")
		if err != nil {
			t.Fatalf("recall %q: %v\n%s", q, err, out)
		}
		start := strings.Index(out, "{")
		if start < 0 {
			t.Fatalf("recall --json 没输出 JSON：\n%s", out)
		}
		var got struct {
			Hits []struct {
				SessionID string `json:"session_id"`
			} `json:"hits"`
		}
		if err := json.Unmarshal([]byte(out[start:]), &got); err != nil {
			t.Fatalf("解析 recall --json: %v\n%s", err, out)
		}
		ids := make([]string, 0, len(got.Hits))
		for _, h := range got.Hits {
			ids = append(ids, h.SessionID)
		}
		return ids
	}
	base := hitIDs("沙箱里跑构建脚本总失败")
	if len(base) < 2 {
		t.Fatalf("fixture 应命中 ≥2 个会话，得到 %v", base)
	}
	for _, q := range []string{"最早 沙箱里跑构建脚本总失败", "最近 沙箱里跑构建脚本总失败"} {
		if got := hitIDs(q); !reflect.DeepEqual(got, base) {
			t.Fatalf("默认关闭时 %q 的命中顺序应与基线一致：got=%v base=%v", q, got, base)
		}
	}
}
