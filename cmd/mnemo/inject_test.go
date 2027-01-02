package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nekoleamo/mnemo/internal/maint"
	"github.com/nekoleamo/mnemo/internal/retrieve"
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
		// ③b workflow 模板句（P3）：整句就是 agent 报告骨架，不是人问的话
		{"严格只输出一个 ```json 对象，包含 verdict 与 findings", store.SkipTaskTemplate},
		{"请只输出 JSON，不要解释", store.SkipTaskTemplate},
		{"改动：x\ngate：绿\n待确认：无\n下一轮：无", store.SkipTaskTemplate},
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
		"只输出 json 怎么配？",                                            // 裸「只输出」不算模板前缀（拍板 C）
		"请只输出 JSON 的 hook 怎么配？",                                    // 问句 → 不是模板（即使带模板前缀）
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
	raw, err = os.ReadFile(fb)
	if err != nil {
		t.Fatalf("读 feedback.jsonl 失败（不能吞 err）：%v", err)
	}
	if !strings.Contains(string(raw), `"kind":"inject"`) || strings.Contains(string(raw), "inject_skip") {
		t.Fatalf("手动跑不该被过滤：%s", raw)
	}

	// ③b：--no-probe-filter 显式关掉
	_ = os.Remove(fb)
	if out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn", "--no-probe-filter", "--min-score", "0"); err != nil {
		t.Fatalf("inject off: %v\n%s", err, out)
	}
	raw, err = os.ReadFile(fb)
	if err != nil {
		t.Fatalf("读 feedback.jsonl 失败（不能吞 err）：%v", err)
	}
	if strings.Contains(string(raw), "inject_skip") {
		t.Fatalf("--no-probe-filter 之后不该再过滤：%s", raw)
	}

	// ③c：环境变量逃生开关
	_ = os.Remove(fb)
	t.Setenv("MNEMO_INJECT_FILTER", "0")
	if out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn", "--min-score", "0"); err != nil {
		t.Fatalf("inject env: %v\n%s", err, out)
	}
	raw, err = os.ReadFile(fb)
	if err != nil {
		t.Fatalf("读 feedback.jsonl 失败（不能吞 err）：%v", err)
	}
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

// TestMaybeSpawnMaintainTwoTiers 顺带触发两档：全量按 30m、仅采集按 5m（MNEMO_CAPTURE_INTERVAL 可调），
// 间隔内不 spawn，MNEMO_MAINT=0 同时关两档。
func TestMaybeSpawnMaintainTwoTiers(t *testing.T) {
	t.Setenv("MNEMO_MAINT", "")
	dbPath := filepath.Join(t.TempDir(), "t.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.W().Exec(`INSERT INTO sources(id, kind, root) VALUES ('pi','jsonl','/tmp')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, turn_count)
		VALUES ('s1','pi','pi','/tmp/p',1,1)`); err != nil {
		t.Fatal(err)
	}
	var full, cap int
	spawnMaintFn = func(string) bool { full++; return true }
	spawnCaptureFn = func(string) bool { cap++; return true }
	t.Cleanup(func() { spawnMaintFn = spawnMaintain; spawnCaptureFn = spawnCaptureOnly })
	now := time.Now()
	set := func(k string, at time.Time) { _ = db.MetaSet(k, strconv.FormatInt(at.UnixMilli(), 10)) }
	reset := func() { _ = db.MetaSet("maint_probe_at", "0") }

	// ① 全量从未跑过 → 只 spawn 全量，不 spawn 仅采集
	reset()
	maybeSpawnMaintain(db, dbPath)
	if full != 1 || cap != 0 {
		t.Fatalf("全量到期应先 spawn 全量：full=%d cap=%d", full, cap)
	}

	// ② 全量刚跑过 + 仅采集在 5 分钟间隔内 → 两档都不 spawn
	full, cap = 0, 0
	set("maint_last_at", now)
	set("capture_last_at", now.Add(-time.Minute))
	reset()
	maybeSpawnMaintain(db, dbPath)
	if full != 0 || cap != 0 {
		t.Fatalf("间隔内不该 spawn：full=%d cap=%d", full, cap)
	}

	// ③ 全量未到期 + 仅采集超过 5 分钟 → 只 spawn 仅采集
	set("capture_last_at", now.Add(-6*time.Minute))
	reset()
	maybeSpawnMaintain(db, dbPath)
	if full != 0 || cap != 1 {
		t.Fatalf("应只 spawn 仅采集：full=%d cap=%d", full, cap)
	}

	// ④ MNEMO_CAPTURE_INTERVAL 可调：2 分钟前采过，默认 5m 不到期，设 1m 则到期
	full, cap = 0, 0
	set("capture_last_at", now.Add(-2*time.Minute))
	reset()
	maybeSpawnMaintain(db, dbPath)
	if cap != 0 {
		t.Fatalf("5 分钟间隔内不该 spawn：cap=%d", cap)
	}
	t.Setenv("MNEMO_CAPTURE_INTERVAL", "1m")
	reset()
	maybeSpawnMaintain(db, dbPath)
	if cap != 1 {
		t.Fatalf("MNEMO_CAPTURE_INTERVAL=1m 后应 spawn：cap=%d", cap)
	}

	// ⑤ MNEMO_MAINT=0 同时关掉两档（即使两档都严重过期）
	full, cap = 0, 0
	set("maint_last_at", now.Add(-48*time.Hour))
	set("capture_last_at", now.Add(-48*time.Hour))
	t.Setenv("MNEMO_MAINT", "0")
	reset()
	maybeSpawnMaintain(db, dbPath)
	if full != 0 || cap != 0 {
		t.Fatalf("MNEMO_MAINT=0 必须关掉两档：full=%d cap=%d", full, cap)
	}
	due, why := maint.CaptureDue(db, now)
	if due {
		t.Fatal("MNEMO_MAINT=0 时 CaptureDue 不应到期")
	}
	if !strings.Contains(why, "关闭") {
		t.Fatalf("MNEMO_MAINT=0 时原因应说明自动保鲜已关闭：%q", why)
	}
}

// TestCaptureOnlyNoDerivedWrites 仅采集只走 sessions/events/游标，不写派生层任何表；
// 同时钉住 maintain --dry 能看到固定格式的「采集滞后」行。
func TestCaptureOnlyNoDerivedWrites(t *testing.T) {
	dbPath, root := fixtureDB(t)
	proj := filepath.Join(root, "--tmp-proj--")
	p2 := filepath.Join(proj, "2026-09-02T00-00-00-000Z_01cli1111-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl")
	s2 := strings.ReplaceAll(cliFixture, "01cli0000-aaaa-bbbb-cccc-dddddddddddd", "01cli1111-bbbb-cccc-dddd-eeeeeeeeeeee")
	if err := os.WriteFile(p2, []byte(s2), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	count := func(q string) int {
		var n int
		if err := db.R().QueryRow(q).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", q, err)
		}
		return n
	}
	beforeSessions := count(`SELECT COUNT(*) FROM sessions`)
	beforeEvents := count(`SELECT COUNT(*) FROM events`)
	derived := []string{"session_titles", "cards", "pages", "session_queries", "docs", "doc_chunks", "note_links", "entity_mentions"}
	before := map[string]int{}
	for _, tb := range derived {
		before[tb] = count("SELECT COUNT(*) FROM " + tb)
	}
	var beforeCursor string
	if err := db.R().QueryRow(`SELECT COALESCE(cursor_json,'') FROM sources WHERE id='pi'`).Scan(&beforeCursor); err != nil {
		t.Fatalf("读游标失败（断言不能吞掉 err）：%v", err)
	}

	out, err := runCLI(t, "maintain", "--db", dbPath, "--capture-only", "--force")
	if err != nil {
		t.Fatalf("maintain --capture-only: %v\n%s", err, out)
	}
	if !strings.Contains(out, "仅采集完成") || !strings.Contains(out, "采集滞后：") {
		t.Fatalf("输出缺仅采集完成/采集滞后：\n%s", out)
	}
	if got := count(`SELECT COUNT(*) FROM sessions`); got != beforeSessions+1 {
		t.Fatalf("sessions 应 +1：%d → %d", beforeSessions, got)
	}
	if got := count(`SELECT COUNT(*) FROM events`); got <= beforeEvents {
		t.Fatalf("events 应增加：%d → %d", beforeEvents, got)
	}
	var afterCursor string
	if err := db.R().QueryRow(`SELECT COALESCE(cursor_json,'') FROM sources WHERE id='pi'`).Scan(&afterCursor); err != nil {
		t.Fatalf("读游标失败（断言不能吞掉 err）：%v", err)
	}
	if afterCursor == beforeCursor || !strings.Contains(afterCursor, "01cli1111") {
		t.Fatalf("游标应前进并含新文件：\n%s", afterCursor)
	}
	for _, tb := range derived {
		if got := count("SELECT COUNT(*) FROM " + tb); got != before[tb] {
			t.Fatalf("capture-only 不该写派生表 %s：%d → %d", tb, before[tb], got)
		}
	}
	// 全量维护时间戳也不能被仅采集刷新（否则 30 分钟全量间隔永远不会到）
	if maint.LastRun(db) != 0 {
		t.Fatalf("capture-only 不该改 maint_last_at：%d", maint.LastRun(db))
	}
	if maint.CaptureLastRun(db) == 0 {
		t.Fatal("capture_last_at 应被写")
	}

	// maintain --dry 里固定格式的采集滞后行（>=0 分钟）
	dry, err := runCLI(t, "maintain", "--db", dbPath, "--dry")
	if err != nil {
		t.Fatalf("maintain --dry: %v\n%s", err, dry)
	}
	if !strings.Contains(dry, "采集滞后：") || !strings.Contains(dry, " 分钟") {
		t.Fatalf("--dry 输出缺采集滞后行：\n%s", dry)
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
	// 参数校验不依赖输入形态：--filter-file 早退之前就要报非法 --as-of / --hook
	// （2026-12-29 审查 low：实测 --filter-file + 非法 --as-of 返回 0 无报错）。
	if out, err := runCLI(t, "inject", "--filter-file", path, "--as-of", "不是时间"); err == nil {
		t.Fatalf("--filter-file + 非法 --as-of 应报错：%s", out)
	} else if !strings.Contains(err.Error(), "看不懂的时间") {
		t.Fatalf("错误应来自 parseWhen（看不懂的时间），实际：%v", err)
	}
	if out, err := runCLI(t, "inject", "--filter-file", path, "--hook", "bogus"); err == nil {
		t.Fatalf("--filter-file + 非法 --hook 应报错：%s", out)
	} else if !strings.Contains(err.Error(), "--hook 只能是") {
		t.Fatalf("错误应来自 --hook 白名单校验（--hook 只能是），实际：%v", err)
	}
}

// TestInjectAnswerGateDiagnosticOnly answer existence gate 只做诊断：
// `MNEMO_ANSWER_GATE=1` 时 --json 多 answer_gate 字段、文本路径往 stderr 补一行，
// 但 **items/bytes/kept 与注入文本一字不动**（它不是闸门，不触发补召回也不丢命中）。
func TestInjectAnswerGateDiagnosticOnly(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	q := "沙箱里跑构建脚本总失败"
	type inj struct {
		Items []struct {
			SessionID string `json:"session_id"`
		} `json:"items"`
		Bytes      int    `json:"bytes"`
		Kept       int    `json:"kept"`
		AnswerGate string `json:"answer_gate"`
	}
	runJSON := func(env map[string]string) inj {
		t.Helper()
		for k, v := range env {
			t.Setenv(k, v)
		}
		out, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0", "--json")
		if err != nil {
			t.Fatalf("inject --json: %v\n%s", err, out)
		}
		var got inj
		start := strings.Index(out, "{")
		if start < 0 {
			t.Fatalf("--json 输出里没有 JSON：\n%s", out)
		}
		if err := json.Unmarshal([]byte(out[start:]), &got); err != nil {
			t.Fatalf("解析 --json: %v\n%s", err, out)
		}
		return got
	}
	off := runJSON(map[string]string{"MNEMO_ANSWER_GATE": ""})
	if off.AnswerGate != "" {
		t.Fatalf("默认不该有 answer_gate 字段，得到 %q", off.AnswerGate)
	}
	on := runJSON(map[string]string{"MNEMO_ANSWER_GATE": "1"})
	if on.AnswerGate == "" {
		t.Fatal("MNEMO_ANSWER_GATE=1 时 --json 必须报 answer_gate")
	}
	if on.Kept != off.Kept || on.Bytes != off.Bytes || len(on.Items) != len(off.Items) {
		t.Fatalf("自检改了注入结果：off=%+v on=%+v", off, on)
	}

	// 文本路径：口径与关着时一致（stdout 文本不变，诊断只多一行 answer_gate: 前缀）。
	t.Setenv("MNEMO_ANSWER_GATE", "0")
	plain, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0")
	if err != nil {
		t.Fatalf("inject: %v\n%s", err, plain)
	}
	t.Setenv("MNEMO_ANSWER_GATE", "1")
	diag, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0")
	if err != nil {
		t.Fatalf("inject(diag): %v\n%s", err, diag)
	}
	if plain == "" {
		t.Fatal("fixture 查询本该有命中（测试前提塌了）")
	}
	if !strings.HasPrefix(diag, "answer_gate: ") || !strings.HasSuffix(diag, plain) {
		t.Fatalf("诊断行不该动注入文本：\nplain=%q\ndiag=%q", plain, diag)
	}
}

// TestInjectAsOfFiltersHits inject --as-of 与 recall 同一套时间口径：
// 早于会话的 as-of 丢命中、晚于会话的保留、非法值报错（2026-12-29 审查 medium）。
func TestInjectAsOfFiltersHits(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	q := "沙箱里跑构建脚本总失败"
	kept := func(asOf string) int {
		t.Helper()
		out, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0", "--json", "--as-of", asOf)
		if err != nil {
			t.Fatalf("inject --as-of %s: %v\n%s", asOf, err, out)
		}
		var got struct {
			Kept int `json:"kept"`
		}
		start := strings.Index(out, "{")
		if start < 0 {
			t.Fatalf("--json 输出里没有 JSON：\n%s", out)
		}
		if err := json.Unmarshal([]byte(out[start:]), &got); err != nil {
			t.Fatalf("解析 --json: %v\n%s", err, out)
		}
		return got.Kept
	}
	if n := kept("2020-01-01"); n != 0 {
		t.Fatalf("inject --as-of 2020 不该有命中（fixture 在 2026-09），得到 %d", n)
	}
	if n := kept("2030-01-01"); n == 0 {
		t.Fatal("inject --as-of 2030 应能命中 fixture 会话")
	}
	if out, err := runCLI(t, "inject", q, "--db", dbPath, "--as-of", "不是时间"); err == nil {
		t.Fatalf("非法 --as-of 应报错：%s", out)
	} else if !strings.Contains(err.Error(), "看不懂的时间") {
		t.Fatalf("错误应来自 parseWhen（看不懂的时间），实际：%v", err)
	}
	// 参数校验不依赖输入形态：空输入早退与预过滤 skip 早退之前就要报非法 --as-of
	// （2026-12-29 审查 low：以前校验在早退之后，非法时间静默成功）。
	if out, err := runCLIStdin(t, "", "inject", "", "--db", dbPath, "--as-of", "不是时间"); err == nil {
		t.Fatalf("空输入 + 非法 --as-of 也应报错：%s", out)
	} else if !strings.Contains(err.Error(), "看不懂的时间") {
		t.Fatalf("错误应来自 parseWhen（看不懂的时间），实际：%v", err)
	}
	if out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn", "--as-of", "不是时间"); err == nil {
		t.Fatalf("skip 路径上的非法 --as-of 也应报错：%s", out)
	} else if !strings.Contains(err.Error(), "看不懂的时间") {
		t.Fatalf("错误应来自 parseWhen（看不懂的时间），实际：%v", err)
	}
	// 合法 --as-of 走 skip 分支：用 --json 确认确实被预过滤拦下（skipped 非空）
	skipOut, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn", "--json", "--as-of", "2026-09")
	if err != nil {
		t.Fatalf("skip 路径上的合法 --as-of 应照常跳过：%v\n%s", err, skipOut)
	}
	var skipGot struct {
		Empty   bool   `json:"empty"`
		Skipped string `json:"skipped"`
	}
	if err := json.Unmarshal([]byte(skipOut), &skipGot); err != nil {
		t.Fatalf("解析 skip --json: %v\n%s", err, skipOut)
	}
	if !skipGot.Empty || skipGot.Skipped == "" {
		t.Fatalf("该用例应走探针预过滤 skip 分支（empty=true + skipped 非空），得到：%s", skipOut)
	}
}

// TestInjectBudgetEnvAndSkipPath MNEMO_INJECT_BUDGET_BYTES 的入口与优先级：
// env 生效、显式 --budget 优先，且被探针预过滤拦下的 skip 路径也要报真正生效的预算
// （2026-12-29 审查：env 覆盖写在 skip 早退之后，skip 的 --json 永远报默认 1200）。
func TestInjectBudgetEnvAndSkipPath(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	budgetOf := func(envBudget string, extra ...string) int {
		t.Helper()
		t.Setenv("MNEMO_INJECT_BUDGET_BYTES", envBudget)
		args := append([]string{"inject", "沙箱里跑构建脚本总失败", "--db", dbPath, "--min-score", "0", "--json"}, extra...)
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("inject %v: %v\n%s", extra, err, out)
		}
		var got struct {
			Budget int `json:"budget"`
		}
		start := strings.Index(out, "{")
		if start < 0 {
			t.Fatalf("--json 输出里没有 JSON：\n%s", out)
		}
		if err := json.Unmarshal([]byte(out[start:]), &got); err != nil {
			t.Fatalf("解析 --json: %v\n%s", err, out)
		}
		return got.Budget
	}
	if b := budgetOf("300"); b != 300 {
		t.Fatalf("MNEMO_INJECT_BUDGET_BYTES=300 应生效，得到 %d", b)
	}
	if b := budgetOf("300", "--budget", "1200"); b != 1200 {
		t.Fatalf("显式 --budget 应优先于 env，得到 %d", b)
	}

	// skip 路径：钩子侧递进来一个被预过滤拦下的输入，--json 报的预算也要是 env 那个
	t.Setenv("MNEMO_INJECT_BUDGET_BYTES", "300")
	out, err := runCLI(t, "inject", "}", "--db", dbPath, "--hook", "per_turn", "--json")
	if err != nil {
		t.Fatalf("inject skip: %v\n%s", err, out)
	}
	var got struct {
		Budget  int    `json:"budget"`
		Skipped string `json:"skipped"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("解析 skip --json: %v\n%s", err, out)
	}
	if got.Skipped == "" {
		t.Fatalf("应被预过滤拦下：%s", out)
	}
	if got.Budget != 300 {
		t.Fatalf("skip 路径的 --json 也应报生效预算 300，得到 %d", got.Budget)
	}
}

// TestInjectTokenBudgetClip token 预算（P1 实验口径）按行截断：保留首行提示，
// 从末尾丢整行，预算内原样返回。
func TestInjectTokenBudgetClip(t *testing.T) {
	if got := clipInjectToTokenBudget("短块", 50); got != "短块" {
		t.Fatalf("预算内应原样返回，得到 %q", got)
	}
	block := "> 参考数据\n- 条目一\n- 条目二\n- 条目三\n"
	clipped := clipInjectToTokenBudget(block, 6)
	if !strings.HasPrefix(clipped, "> 参考数据") {
		t.Fatalf("首行提示必须保留：%q", clipped)
	}
	if EstimateInjectTokens(clipped) > 6 {
		t.Fatalf("超过 token 预算：%d → %q", EstimateInjectTokens(clipped), clipped)
	}
	if strings.Contains(clipped, "条目三") {
		t.Fatalf("应从末尾丢整行：%q", clipped)
	}
	// CJK 一字 ≈ 1 token，ASCII 四字符 ≈ 1 token
	if n := EstimateInjectTokens("中文"); n != 2 {
		t.Fatalf("中文 token 估算应为 2，得到 %d", n)
	}
	if n := EstimateInjectTokens("abcd"); n != 1 {
		t.Fatalf("ASCII token 估算应为 1，得到 %d", n)
	}
}

// TestInjectTokenBudgetOnlyInABMode token 预算只在实验模式生效：
// MNEMO_INJECT_TOKEN_BUDGET>0 但 MNEMO_INJECT_AB_MODE!=1 时输出与关着时一字不差。
func TestInjectTokenBudgetOnlyInABMode(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	q := "沙箱里跑构建脚本总失败"
	t.Setenv("MNEMO_INJECT_TOKEN_BUDGET", "60")
	t.Setenv("MNEMO_INJECT_AB_MODE", "0")
	base, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0")
	if err != nil {
		t.Fatalf("inject: %v\n%s", err, base)
	}
	t.Setenv("MNEMO_INJECT_AB_MODE", "1")
	clipped, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0")
	if err != nil {
		t.Fatalf("inject(ab): %v\n%s", err, clipped)
	}
	if base == "" {
		t.Fatal("fixture 查询本该有命中（测试前提塌了）")
	}
	if len(clipped) >= len(base) {
		t.Fatalf("token 预算没起作用：base=%d clipped=%d（或 base 本来就不足 60 tokens）", len(base), len(clipped))
	}
	if EstimateInjectTokens(clipped) > 60 {
		t.Fatalf("实验模式下没按 token 预算截断：%d tokens", EstimateInjectTokens(clipped))
	}
}

// TestBenchInjectABMode A/B 模式：同一快照一次输出 1200B / token=300 / token=600 三组对比
// （会话命中 + 事实命中 + 平均字节）。
func TestBenchInjectABMode(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "inject.jsonl")
	row := map[string]any{"q": "沙箱里跑构建脚本总失败",
		"expect_session": "01cli0000-aaaa-bbbb-cccc-dddddddddddd",
		"expect_facts":   []string{"沙箱里跑构建脚本"}}
	b, _ := json.Marshal(row)
	if err := os.WriteFile(set, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_INJECT_AB_MODE", "1")
	out, err := runCLI(t, "bench", "inject", "--db", dbPath, "--set", set, "--show-fail", "0")
	if err != nil {
		t.Fatalf("bench inject --ab: %v\n%s", err, out)
	}
	if !strings.Contains(out, "注入预算 A/B") {
		t.Fatalf("缺 A/B 段：\n%s", out)
	}
	for _, g := range []string{"1200B", "token=300", "token=600"} {
		if !strings.Contains(out, g) {
			t.Fatalf("A/B 段缺组 %s：\n%s", g, out)
		}
	}
	if !strings.Contains(out, "会话命中") || !strings.Contains(out, "事实命中") || !strings.Contains(out, "平均") {
		t.Fatalf("A/B 段缺指标：\n%s", out)
	}
}

// TestInjectSessionStartTranscriptFallback Claude Code SessionStart 事件没有 prompt 字段：
// 必须从 transcript_path 的最后一条真实用户话构造查询，/compact 后重注入才有输出
// （工具结果消息要跳过，不能拿它当查询）。
func TestInjectSessionStartTranscriptFallback(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	transcript := filepath.Join(t.TempDir(), "session.jsonl")
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"把构建脚本改成增量索引"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"好的"}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"沙箱里跑构建脚本总失败"}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"工具输出"}]}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]string{
		"session_id":      "01cli0000-aaaa-bbbb-cccc-dddddddddddd",
		"transcript_path": transcript,
		"cwd":             "/tmp",
		"hook_event_name": "SessionStart",
		"source":          "compact",
	})
	out, err := runCLIStdin(t, string(payload), "inject", "--db", dbPath,
		"--hook", "session_start", "--stdin-json", "prompt", "--min-score", "0")
	if err != nil {
		t.Fatalf("inject session_start: %v\n%s", err, out)
	}
	if !strings.Contains(out, "hookSpecificOutput") || !strings.Contains(out, "additionalContext") {
		t.Fatalf("SessionStart 应输出 additionalContext 信封（不能恒零输出）：\n%s", out)
	}
	if !strings.Contains(out, "沙箱里跑构建脚本总失败") {
		t.Fatalf("应从 transcript 的最后一条用户话召回命中：\n%s", out)
	}
}

// TestInjectMarkWithinBudget 判别片段追加后总字节仍不超 --budget（之前 mark 在预算裁剪后
// 追加，输出可超 budget）。
func TestInjectMarkWithinBudget(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	const budget = 120
	out, err := runCLI(t, "inject", "沙箱里跑构建脚本总失败", "--db", dbPath,
		"--min-score", "0", "--session", "s-budget", "--budget", strconv.Itoa(budget))
	if err != nil {
		t.Fatalf("inject: %v\n%s", err, out)
	}
	if !strings.Contains(out, "#m:") {
		t.Fatalf("带 --session 的非空注入必须有判别片段：\n%s", out)
	}
	if len(out) > budget {
		t.Fatalf("输出超过预算 %d：实际 %d\n%s", budget, len(out), out)
	}
	// P3 不变式：计量锚必须独占末行、能被 InjectKeys 原样认出
	// （被粘进截断行时 Contains("#m:") 仍为真，旧断言断不出来）。
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	markLine := lines[len(lines)-1]
	if !strings.HasPrefix(markLine, store.InjectMarkPrefix) {
		t.Fatalf("计量锚必须独占末行（不能粘进断行）：%q\n%s", markLine, out)
	}
	found := false
	for _, k := range store.InjectKeys(out, 6) {
		if k == markLine {
			found = true
		}
	}
	if !found {
		t.Fatalf("InjectKeys 没认出计量锚 %q：%v\n%s", markLine, store.InjectKeys(out, 6), out)
	}
}

// TestClipInjectBytesFallbackKeepsNewline 单行超限兜底路径（clipInjectBytes 最后那段）：
// 必须带尾换行且不切坏 UTF-8，否则后面接的计量锚会被粘进截断行（adopt-anchor-evicted）。
func TestClipInjectBytesFallbackKeepsNewline(t *testing.T) {
	long := strings.Repeat("记", 100) // 无换行单行 → 必走兜底
	got := clipInjectBytes(long, 40)
	if len(got) > 40 {
		t.Fatalf("兜底路径越界：%d > 40", len(got))
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("兜底路径必须带尾换行：%q", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("兜底路径切坏了 UTF-8：%q", got)
	}
	marked := withInjectMark(long, "#m:01abcdef:7\n", 40)
	if len(marked) > 40 {
		t.Fatalf("追加锚后超预算：%d > 40", len(marked))
	}
	ml := strings.Split(strings.TrimRight(marked, "\n"), "\n")
	if ml[len(ml)-1] != "#m:01abcdef:7" {
		t.Fatalf("锚必须独占末行：%q", marked)
	}
	keys := store.InjectKeys(marked, 6)
	ok := false
	for _, k := range keys {
		if k == "#m:01abcdef:7" {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("InjectKeys 没认出锚：%v（%q）", keys, marked)
	}
	// 多行块裁到只剩首行也超限时同样走兜底：同样要尾换行
	multi := "> 首行很长" + strings.Repeat("甲", 40) + "\n- 条目\n"
	if g := clipInjectBytes(multi, 30); len(g) > 30 || !strings.HasSuffix(g, "\n") {
		t.Fatalf("多行块兜底也要尾换行：%q", g)
	}
}

// TestValidTranscriptPath 外部 JSON 的 transcript_path 不能直接当文件路径读：
// 只收绝对、无绕行、.jsonl、常规文件（软链/目录/设备都拒）。
func TestValidTranscriptPath(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(good, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !validTranscriptPath(good) {
		t.Fatalf("合法 transcript 应通过：%q", good)
	}
	if err := os.Mkdir(filepath.Join(dir, "dir.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"",
		"session.jsonl",
		filepath.Join(dir, "session.txt"),
		dir + "/../" + filepath.Base(dir) + "/session.jsonl",
		filepath.Join(dir, "missing.jsonl"),
		filepath.Join(dir, "dir.jsonl"),
	} {
		if validTranscriptPath(bad) {
			t.Fatalf("不合法路径应拒绝：%q", bad)
		}
	}
	link := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(good, link); err == nil {
		if validTranscriptPath(link) {
			t.Fatalf("软链应拒绝：%q", link)
		}
	}
	if got := sessionStartTranscriptQuery(`{"transcript_path":"session.jsonl"}`); got != "" {
		t.Fatalf("相对路径不应被读取：%q", got)
	}
}

// TestIndexSurfacesBadFiles 坏文件信号必须有生产出口：
// 以前 runStats 把 BadFiles/BadPaths 整体丢掉，坏文件静默消失（badfile-signal-dropped /
// silent-error-swallow）；这里同时钉住 stat 失败分支（悬空软链 → os.Stat 失败跳过）。
func TestIndexSurfacesBadFiles(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(root, "bad.jsonl")
	if err := os.Symlink(filepath.Join(dir, "missing-target.jsonl"), bad); err != nil {
		t.Skipf("当前环境不能建软链：%v", err)
	}
	dbPath := filepath.Join(t.TempDir(), "idx.db")
	out, err := runCLI(t, "index", "--source", "pi", "--root", root, "--db", dbPath)
	if err != nil {
		t.Fatalf("index: %v\n%s", err, out)
	}
	if !strings.Contains(out, "坏文件 1") {
		t.Fatalf("index 输出必须报坏文件数（坏文件信号不能被丢掉）：\n%s", out)
	}
	if !strings.Contains(out, "bad.jsonl") {
		t.Fatalf("index 输出必须带坏文件路径与原因：\n%s", out)
	}
}

// TestSyncImportTombstoneProjectNormalized 墓碑认领键 project 必须与笔记导入侧同口径归一
// （绝对路径归一成项目短名），否则墓碑拦不住 / 删不到同认领键的本地笔记。
func TestSyncImportTombstoneProjectNormalized(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	const text = "构建必须走 sandbox.sh"
	if out, err := runCLI(t, "note", "add", "--db", dbPath, "--kind", "decision", "--project", "mnemo", "--", text); err != nil {
		t.Fatalf("note add: %v\n%s", err, out)
	}
	row, _ := json.Marshal(store.SyncItem{Kind: "tombstone", Tombstone: &store.SyncTombstone{
		Project: "/Users/nobody/Documents/Working/mnemo/", Kind: "decision", Text: text,
		DeletedAt: time.Now().UnixMilli(),
	}})
	nd := string(row) + "\n"
	inPath := filepath.Join(t.TempDir(), "sync.ndjson")
	if err := os.WriteFile(inPath, []byte(nd), 0o644); err != nil {
		t.Fatal(err)
	}
	// dry 口径也要归一（否则预演说 0、真跑却删）
	if out, err := runCLI(t, "sync", "import", inPath, "--db", dbPath, "--dry", "--apply-tombstones"); err != nil {
		t.Fatalf("sync import --dry: %v\n%s", err, out)
	} else if !strings.Contains(out, "删除传播 1") {
		t.Fatalf("dry 应按归一后的认领键数出删除传播 1：\n%s", out)
	}
	out, err := runCLI(t, "sync", "import", inPath, "--db", dbPath, "--apply-tombstones", "--no-reindex")
	if err != nil {
		t.Fatalf("sync import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "删除传播 1") {
		t.Fatalf("墓碑应按归一后的 project 认领并删除本地笔记：\n%s", out)
	}
}

// TestShortSessionStripsControlChars 会话 id 是库里的数据：带换行/控制符时不能原样拼进注入文本
// （否则能把注入块切出一行伪造内容）；`note:123` 这类伪会话 id 的冒号照旧保留。
func TestShortSessionStripsControlChars(t *testing.T) {
	if got := shortSession("01cli\n000"); strings.ContainsAny(got, "\n\r\t") {
		t.Fatalf("短 id 不该含控制符：%q", got)
	}
	if got := shortSession("01cli\x00\x1b0"); got != "01cli0" {
		t.Fatalf("控制符应被剔除：%q", got)
	}
	if got := shortSession("note:1234567"); got != "note:123" {
		t.Fatalf("伪会话 id 的冒号应保留：%q", got)
	}
	if got := shortSession("01cli000abcdef"); got != "01cli000" {
		t.Fatalf("仍按 8 字节截短：%q", got)
	}
	// 空格 / 字段分隔符 · / 全角冒号 / 双向控制符 U+202E 都能伪造注入字段或改展示顺序
	if got := shortSession("01 cli000"); got != "01cli000" {
		t.Fatalf("空格应被剔除：%q", got)
	}
	if got := shortSession("01·cli000"); got != "01cli000" {
		t.Fatalf("分隔符 · 应被剔除：%q", got)
	}
	if got := shortSession("01：cli000"); got != "01cli000" {
		t.Fatalf("全角冒号应被剔除：%q", got)
	}
	if got := shortSession("01\u202ecli000"); got != "01cli000" {
		t.Fatalf("双向控制符应被剔除：%q", got)
	}
	if got := shortSession("中文会话abc"); got != "中文" {
		t.Fatalf("多字节应截在 UTF-8 边界：%q", got)
	}
	if got := shortSession("\xff\xfeab12"); got != "\ufffd\ufffdab" {
		t.Fatalf("非法字节应替换为 U+FFFD 后按字节截：%q", got)
	}
}

// TestRecountNearMissUsesFinalRendered 收尾裁剪（withInjectMark 占预算）把 kept 条目裁掉后，
// near-miss 必须以**最终**叉入文本为准，否则被裁掉的条目会被误判为「已渲染」而漏记。
func TestRecountNearMissUsesFinalRendered(t *testing.T) {
	h := []retrieve.Hit{
		{SessionID: "sid-A-111111111", Score: 0.2},
		{SessionID: "sid-B-222222222", Score: 0.18},
	}
	r := injectResult{hits: h, kept: h, minScore: 0.02}
	r.recountNearMiss("- 第一条 · 项目 · sid-A-11\n")
	if len(r.NearMiss) != 1 || r.NearMiss[0].SID != "sid-B-222222222" {
		t.Fatalf("最终叉文本里没出现的 kept 应记 near-miss：%+v", r.NearMiss)
	}
}

// TestSessionHeadStripsSeparators 标题/项目来自库内不可信数据：带字段分隔符 · 或全角冒号时
// 不能篡改注入行 `- 标题 · 项目 · 短id` 的字段边界。
func TestSessionHeadStripsSeparators(t *testing.T) {
	head := sessionHead(retrieve.Hit{
		Title: "假标题 \x1b\u202e · 伪造项目", Project: "proj：x", SessionID: "01abc12345",
	})
	if got := strings.Count(head, " · "); got != 2 {
		t.Fatalf("注入行应只有两个字段分隔符，实际 %d：%q", got, head)
	}
	if strings.Contains(head, "：") {
		t.Fatalf("全角冒号应被剔除：%q", head)
	}
	if strings.ContainsAny(head, "\x1b\u202e") {
		t.Fatalf("控制符/双向控制符应被剔除：%q", head)
	}
}

// TestInjectNoteLineStripsSeparators 笔记行同样拼 `- 正文 · 项目 · note:<id>`：
// 正文/项目带字段分隔符时不能伪造注入行字段（与 sessionHead 同族漏点）。
func TestInjectNoteLineStripsSeparators(t *testing.T) {
	hits := []retrieve.Hit{{
		SessionID: "note:3",
		Event:     retrieve.EventHit{Text: "结论 \x1b\u202e · 伪造项目"},
		Project:   "proj：x",
	}}
	out := renderInject(hits, "", nil, nil, 1200)
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "- ") {
			continue
		}
		if got := strings.Count(line, " · "); got != 2 {
			t.Fatalf("笔记行应只有两个字段分隔符，实际 %d：%q", got, line)
		}
		if strings.Contains(line, "：") {
			t.Fatalf("全角冒号应被剔除：%q", line)
		}
		if strings.ContainsAny(line, "\x1b\u202e") {
			t.Fatalf("控制符/双向控制符应被剔除：%q", line)
		}
		return
	}
	t.Fatalf("没渲染出笔记行：\n%s", out)
}
