package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestProbeSkipReason 探针输入预过滤的表驱动单测。
//
// 四类真样例逐字取自线上 query_log（2026-12-15 前后的零命中 inject 行），保留项同样是真输入：
// 过滤只允许砍"没有自然语言特征"的机器输入，砍到真人短句就是事故（注入变成哑巴）。
func TestProbeSkipReason(t *testing.T) {
	drop := []struct{ q, want string }{
		// ① 纯代码/JSON 括号行
		{"}", store.SkipPunctOnly},
		{"```", store.SkipPunctOnly},
		{"{\n  \"a\": 1,\n}", store.SkipPayload},
		{"</body>\n</html>", store.SkipPayload},
		{"<system>\n\n</system>", store.SkipPayload},
		{`{"tool":"read","args":{"path":"/Users/x/notes.md","limit":80}}`, store.SkipPayload},
		{`[{"severity":"high","file":"desktop/app/tray.go","line":97,"issue":"托盘菜单在 Windows 无响应"}]`, store.SkipPayload},
		// ② git diff / shell 命令行
		{"git diff a7d6c3b..3ea3da1 -- cmd/mnemo/exclude.go cmd/mnemo/exclude_test.go", store.SkipCommandLine},
		{`取改动用：git diff 6bd6ce6..HEAD -- "CHANGELOG.md" "README.md" "cmd/mnemo/golden.go"`, store.SkipCommandLine},
		{"cd /Users/x/Documents/Working/mnemo && ./bin/mnemo maintain --db ./mnemo.db --quiet", store.SkipCommandLine},
		// ③ 子代理模板头
		{"Task: 审查范围是 HEAD~1..HEAD（若下文的 note 给了 diff 落盘路径就先 read 它）。这次改动的文件共 6 个", store.SkipTaskTemplate},
		{"你是独立终审（第二次，不要参考任何已有结论）。审查范围是 6bd6ce6..HEAD：在仓库根执行 git diff", store.SkipTaskTemplate},
		// ④ 路径:行号引用
		{"cmd/mnemo/ui_view.go: pageRevsVM:1109,", store.SkipPathRef},
		{"- cmd/mnemo/ui_view.go: pageRevsVM:1109, pageRevVM:1142", store.SkipPathRef},
		// ⑤ 代码/脚本粘贴
		{"```bash\nset -euo pipefail\ngo build ./...\n```", store.SkipCodeDump},
		{"#!/bin/sh\nif [ -f a ]; then\n  echo ok\nfi\nexit 0", store.SkipCodeDump},
	}

	keep := []string{
		"怎么把 mnemo 装到远程 Linux 机器？",
		"在最新的设计里，memory 抽取的提示词是哪个文件？",
		"What's the current version of the ranking model?",
		"用 go 写一个 lru",
		"mnemo 现在有什么方式可以维护数据库",
		"P0-3进度",
		"好的",
		"继续3d-3g",
		"已公开，核验",
		"mkdir: cannot create directory ‘.ssh’: Permission denied", // 工具报错原文：不是命令，也不该被当成代码
		"[Role definition omitted, 11666 chars total]",             // 方括号开头但不是 JSON 数组
		"internal/store/adopt.go:45 AdoptStatsOf 里 cut 的边界是什么",     // 路径引用 + 中文提问 → 人在说话
		"git diff 怎么用才能只看某个文件？",                                    // 含问号 → 是提问
	}
	for _, c := range drop {
		if got := store.ProbeSkipReason(c.q); got != c.want {
			t.Errorf("应过滤: %q → got %q want %q", firstLines(c.q), got, c.want)
		}
	}
	for _, q := range keep {
		if got := store.ProbeSkipReason(q); got != "" {
			t.Errorf("不该过滤: %q → %q", firstLines(q), got)
		}
	}
}

// firstLines 测试失败信息里只带前两行（多行样例整条打出来没法读）。
func firstLines(s string) string {
	if i := strings.Index(s, "\n"); i >= 0 {
		if j := strings.Index(s[i+1:], "\n"); j >= 0 {
			return s[:i+1+j] + " …"
		}
	}
	return s
}

// TestInjectProbeFilterWiring 过滤器接在探针入口上：不发查询、零输出、但要留痕。
//
// 钉住三件事：① per_turn 的机器输入零输出且不碰召回；② 记账写的是 inject_skip（不是 inject）；
// ③ 人手动跑（不带 --hook）与 --no-probe-filter 都照旧发查询。
func TestInjectProbeFilterWiring(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	fb := filepath.Join(filepath.Dir(dbPath), "feedback.jsonl")
	_ = os.Remove(fb)

	// ① + ②：per_turn 递进来一个 '}' —— 不许有输出，但要留痕
	out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn", "--session", "s-filter")
	if err != nil {
		t.Fatalf("inject: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("被过滤的输入不该有任何输出：\n%s", out)
	}
	raw, err := os.ReadFile(fb)
	if err != nil {
		t.Fatalf("应留痕 feedback.jsonl：%v", err)
	}
	if !strings.Contains(string(raw), `"mode":"inject_skip"`) || !strings.Contains(string(raw), `"skip":"punct_only"`) {
		t.Fatalf("留痕内容不对（要 mode=inject_skip + skip=punct_only）：\n%s", raw)
	}
	if strings.Contains(string(raw), `"keys"`) {
		t.Fatalf("被过滤的行不该有判别片段：\n%s", raw)
	}

	// ①b：--json 契约 —— 被过滤时与正常路径同一套 schema（kept=0 / latency_ms=0，不是缺字段）
	if out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn",
		"--json", "--session", "s-filter"); err != nil {
		t.Fatalf("inject --json: %v\n%s", err, out)
	} else {
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("--json 输出不是 JSON：%v\n%s", err, out)
		}
		if got["empty"] != true || got["kept"] != float64(0) || got["latency_ms"] != float64(0) {
			t.Fatalf("--json 契约不对（要 empty=true / kept=0 / latency_ms=0）：%v", got)
		}
		if got["skipped"] != "punct_only" {
			t.Fatalf("--json 应带 skipped=punct_only：%v", got)
		}
		items, ok := got["items"].([]any)
		if !ok || len(items) != 0 {
			t.Fatalf("--json items 应为空数组 []：%v", got["items"])
		}
	}

	// ③a：同样的输入，人手动跑（不带 --hook）→ 照常发查询，记成 inject
	_ = os.Remove(fb)
	if out, err := runCLI(t, "inject", "}", "--db", dbPath, "--min-score", "0"); err != nil {
		t.Fatalf("inject cli: %v\n%s", err, out)
	}
	raw, _ = os.ReadFile(fb)
	if !strings.Contains(string(raw), `"kind":"inject"`) || strings.Contains(string(raw), "inject_skip") {
		t.Fatalf("手动跑不该被过滤：%s", raw)
	}

	// ③b：--no-probe-filter 显式关掉
	_ = os.Remove(fb)
	if out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn", "--no-probe-filter", "--min-score", "0"); err != nil {
		t.Fatalf("inject off: %v\n%s", err, out)
	}
	raw, _ = os.ReadFile(fb)
	if strings.Contains(string(raw), "inject_skip") {
		t.Fatalf("--no-probe-filter 之后不该再过滤：%s", raw)
	}

	// ③c：环境变量逃生开关
	_ = os.Remove(fb)
	t.Setenv("MNEMO_INJECT_FILTER", "0")
	if out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn", "--min-score", "0"); err != nil {
		t.Fatalf("inject env: %v\n%s", err, out)
	}
	raw, _ = os.ReadFile(fb)
	if strings.Contains(string(raw), "inject_skip") {
		t.Fatalf("MNEMO_INJECT_FILTER=0 之后不该再过滤：%s", raw)
	}
}

// TestProbeFilterDoesNotChangeHits 过滤只决定"要不要发查询"，不改命中内容。
//
// 这是卡里的硬闸门（阶段 1 的判据一条不许掉）：同一条自然语言查询，走钩子与走手动必须
// 输出同一段注入文本。
func TestProbeFilterDoesNotChangeHits(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	q := "沙箱里跑构建脚本总失败"
	cli, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0")
	if err != nil {
		t.Fatalf("inject cli: %v", err)
	}
	hook, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0", "--hook", "per_turn")
	if err != nil {
		t.Fatalf("inject hook: %v", err)
	}
	if strings.TrimSpace(cli) == "" {
		t.Fatal("fixture 查询本该有命中（测试前提塌了）")
	}
	if cli != hook {
		t.Fatalf("过滤改动了命中内容：\ncli=%q\nhook=%q", cli, hook)
	}
}

// TestProbeFilterDrainAccounting 落库后的口径：inject_skip 不算注入次数、不进 inject_log、
// 但能在 query_log 里逐条对账（阶段 5 复量就靠这个）。
func TestProbeFilterDrainAccounting(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	fb := filepath.Join(filepath.Dir(dbPath), "feedback.jsonl")
	_ = os.Remove(fb)
	if out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn"); err != nil {
		t.Fatalf("inject skip: %v\n%s", err, out)
	}
	if out, err := runCLI(t, "inject", "沙箱构建", "--db", dbPath, "--hook", "per_turn", "--min-score", "0"); err != nil {
		t.Fatalf("inject hit: %v\n%s", err, out)
	}
	out, err := runCLI(t, "feedback", "--db", dbPath, "--drain", "--days", "3650")
	if err != nil {
		t.Fatalf("feedback: %v\n%s", err, out)
	}
	if !strings.Contains(out, "注入 1 次") {
		t.Fatalf("被过滤的那条不许算进注入次数：\n%s", out)
	}
	if !strings.Contains(out, "探针预过滤 1 条") {
		t.Fatalf("摘要要单独报出预过滤：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mode, reason string
	var nInject int
	if err := db.R().QueryRow(`SELECT mode, skip_reason FROM query_log WHERE COALESCE(q,'')='}'`).Scan(&mode, &reason); err != nil {
		t.Fatalf("留痕行没落库：%v", err)
	}
	if mode != store.ModeInjectSkip || reason != store.SkipPunctOnly {
		t.Fatalf("落库口径不对：mode=%s skip_reason=%s", mode, reason)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM inject_log`).Scan(&nInject); err != nil {
		t.Fatal(err)
	}
	if nInject != 1 {
		t.Fatalf("inject_log 只该有真注入 1 行，得到 %d", nInject)
	}
}

// TestInjectFilterFileReplay --filter-file 复量入口：喂导出样本，逐行打原因码 + 汇总行。
func TestInjectFilterFileReplay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	rows := []map[string]string{{"q": "}"}, {"q": "Task: 审查范围是 HEAD~1..HEAD"}, {"q": "好的"}}
	b, _ := json.Marshal(rows)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "inject", "--filter-file", path, "--db", filepath.Join(dir, "none.db"))
	if err != nil {
		t.Fatalf("replay: %v\n%s", err, out)
	}
	for _, want := range []string{"punct_only", "task_template", "样本 3 · 不发查询 2 (66.7%)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("复量输出缺 %q：\n%s", want, out)
		}
	}
	// 复量模式不许建库、不许写 feedback.jsonl
	if _, err := os.Stat(filepath.Join(dir, "none.db")); !os.IsNotExist(err) {
		t.Fatal("--filter-file 不该打开或创建数据库")
	}
	if _, err := os.Stat(filepath.Join(dir, "feedback.jsonl")); !os.IsNotExist(err) {
		t.Fatal("--filter-file 不该记账")
	}
}
