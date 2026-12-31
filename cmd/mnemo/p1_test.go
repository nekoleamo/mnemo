package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestNoteDiffTokens 改写 diff：按词/字切分，不出现"从单词中间劈开"的碎片。
//
// 第一版按字符切，输出 `ygo 不在 workspace,必须` / `nemo 项目里 webapp …` ——
// 读起来比不看 diff 还费劲。这条钉住"要么整词、要么不显示"。
func TestNoteDiffTokens(t *testing.T) {
	b, a := diffText("webapp 不在 workspace,必须 GOWORK=off",
		"mnemo 项目里 webapp 不在 workspace，构建必须设 GOWORK=off")
	if strings.HasPrefix(b, "ygo") || strings.HasPrefix(a, "nemo") {
		t.Fatalf("不该从单词中间切开：%q / %q", b, a)
	}
	if !strings.Contains(b, "webapp") || !strings.Contains(a, "mnemo") {
		t.Fatalf("差异段应包含整词：%q / %q", b, a)
	}
	// 相同文本 → 无 diff（不会误报"改写前/改写后"）
	if x, y := diffText("同一句", "同一句"); x != "" || y != "" {
		t.Fatalf("相同文本不该有 diff：%q %q", x, y)
	}
	// 纯追加：前面加主语
	b2, a2 := diffText("沙箱里跑 pnpm build 必失败", "demo 项目里沙箱跑 pnpm build 必失败")
	if b2 == "" || a2 == "" {
		t.Fatalf("追加场景也要有差异段：%q %q", b2, a2)
	}
}

// TestNoteReviewShowsDiff 改写过的 pending 笔记，review 时能看到"改写前/改写后"。
//
// 为什么必须有：note refine 会把正文换成自包含句子（实测 +1.09 分），
// 但 accept 前看不见改了什么 = 盲签一次不可见的数据修改。
func TestNoteReviewShowsDiff(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.AddNote(store.Note{Project: "demo", Kind: "convention", State: "pending",
		Text: "改成点击一律回到 Go 侧"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateNote(id, store.NotePatch{Text: "demo 的点歌界面里，点击操作一律回到 Go 侧处理"}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLIStdin(t, "q\n", "note", "review", "--db", dbPath)
	if err != nil {
		t.Fatalf("review: %v\n%s", err, out)
	}
	if !strings.Contains(out, "改写前") || !strings.Contains(out, "改写后") {
		t.Fatalf("rewrite 过的笔记 review 应显示 diff：\n%s", out)
	}
	if !strings.Contains(out, "demo") {
		t.Fatalf("diff 里应出现新内容：\n%s", out)
	}
}

// TestSessionsLsAndShowJSON sessions 的 JSON 出口是 GUI「记忆浏览」页的数据源。
func TestSessionsLsAndShowJSON(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('abc12345-full','pi','pi','/tmp/p', 1700000000000, '一次排查', 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "abc12345-full", TurnIdx: 1, TS: 1, Role: "user", Kind: "turn", Text: "为什么召回变差了"},
		{SessionID: "abc12345-full", TurnIdx: 2, TS: 2, Role: "assistant", Kind: "turn", Text: "因为 tail 模式下还算了 docHits"},
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "sessions", "ls", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("sessions ls: %v\n%s", err, out)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("不是合法 JSON：%v\n%s", err, out)
	}
	// fixture 库里已有一条会话，所以按 short 找到我们这条即可
	var mine map[string]any
	for _, r := range rows {
		if r["short"] == "abc12345" {
			mine = r
		}
	}
	if mine == nil {
		t.Fatalf("没列出目标会话（短 id 应取前 8 位）：%+v", rows)
	}
	if n, _ := mine["events"].(float64); int(n) != 2 {
		t.Fatalf("事件数应为 2：%v", mine["events"])
	}
	// 最近优先：started_at 大的排前面
	if len(rows) > 1 {
		first, _ := rows[0]["started_at"].(float64)
		second, _ := rows[1]["started_at"].(float64)
		if first < second {
			t.Fatalf("应按 started_at 倒序：%v < %v", first, second)
		}
	}

	// show 支持 8 位前缀（人不会敲 36 位 uuid）
	out, err = runCLI(t, "sessions", "show", "abc12345", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("sessions show: %v\n%s", err, out)
	}
	var detail struct {
		Session map[string]any   `json:"session"`
		Events  []map[string]any `json:"events"`
	}
	if err := json.Unmarshal([]byte(out), &detail); err != nil {
		t.Fatalf("show 不是合法 JSON：%v\n%s", err, out)
	}
	if len(detail.Events) != 2 {
		t.Fatalf("事件数不对：%+v", detail.Events)
	}
	if s, _ := detail.Events[1]["text"].(string); !strings.Contains(s, "docHits") {
		t.Fatalf("事件正文不对：%q", s)
	}
	// 找不到的 id 要给可执行的下一步
	_, err = runCLI(t, "sessions", "show", "zzz", "--db", dbPath)
	if err == nil || !strings.Contains(err.Error(), "sessions ls") {
		t.Fatalf("找不到会话时应提示 sessions ls：%v", err)
	}
}

// TestDoctorJSON doctor --json 与终端文本来自同一批输出行（不另写一套判断）。
func TestDoctorJSON(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	out, err := runCLI(t, "doctor", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("doctor --json: %v\n%s", err, out)
	}
	var res struct {
		Problems int `json:"problems"`
		OK       int `json:"ok"`
		Checks   []struct {
			Level string `json:"level"`
			Text  string `json:"text"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("不是合法 JSON：%v\n%s", err, out)
	}
	if len(res.Checks) == 0 {
		t.Fatal("checks 不该为空")
	}
	var sawSchema bool
	for _, c := range res.Checks {
		if strings.Contains(c.Text, "schema v") {
			sawSchema = true
			if c.Level != "ok" {
				t.Fatalf("新库 schema 检查应为 ok：%+v", c)
			}
		}
	}
	if !sawSchema {
		t.Fatalf("应含 schema 检查：%+v", res.Checks)
	}
}

// TestInitSuggestsDocRoots 新库（没登记文档目录）时，init 要给出两条 doc 命令。
//
// 理由：doc 的尾部参考是"默认开"的，但空库时永远没反应 —— 用户只会以为功能坏了。
func TestInitSuggestsDocRoots(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fresh.db")
	out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", t.TempDir(), "--claude-root", t.TempDir())
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if !strings.Contains(out, "doc roots add") || !strings.Contains(out, "doc find") {
		t.Fatalf("没登记文档目录时应提示两条 doc 命令：\n%s", out)
	}
	// 登记之后不再提示（避免每次 init 都刷一遍）
	if _, err := runCLI(t, "doc", "roots", "add", t.TempDir(), "--db", dbPath); err != nil {
		t.Fatalf("doc roots add: %v", err)
	}
	out, err = runCLI(t, "init", "--db", dbPath, "--pi-root", t.TempDir(), "--claude-root", t.TempDir())
	if err != nil {
		t.Fatalf("init2: %v\n%s", err, out)
	}
	if strings.Contains(out, "doc roots add") {
		t.Fatalf("已登记目录后不该再提示：\n%s", out)
	}
}

// TestBenchSaveAndDoctorFreshness 评测成绩落库 → doctor 能判断是否过期。
//
// 为什么钉这条（P1 第 9 项）：全量评测集的数字长期只活在 docs/bench-*.md 里，而库会被重建、
// 通道会被删、权重会被改 —— 文档还留旧数字，后来人拿它当现状。落库后体检能直说
// "跑的时候 470 个会话、现在 482 个"。
func TestBenchSaveAndDoctorFreshness(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rows := []store.BenchResult{
		{Kind: "needles", N: 10, Hit1: 8, Hit3: 9, Hit8: 10, MRR: 0.85, P50MS: 17, P95MS: 48},
		{Kind: "合计", N: 10, Hit1: 8, Hit3: 9, Hit8: 10, MRR: 0.85, P50MS: 17, P95MS: 48},
	}
	var total int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveBenchResults("bench/golden/needles-950.jsonl", "base", "", rows, total, store.BenchProvenance{Version: "test-build", Commit: "test"}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	var buf strings.Builder
	warnCalls, okCalls := 0, 0
	warn := func(f string, a ...any) { warnCalls++; fmt.Fprintf(&buf, "WARN "+f+"\n", a...) }
	okf := func(f string, a ...any) { okCalls++; fmt.Fprintf(&buf, "OK "+f+"\n", a...) }

	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	benchFreshCheck(&buf, warn, okf, db2, total, 0.10, 168*time.Hour)
	if warnCalls != 0 || okCalls == 0 {
		t.Fatalf("语料没变时应是 ok：\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "8/9/10") {
		t.Fatalf("应打出成绩：\n%s", buf.String())
	}

	// 语料涨 20% → 报"可能过期"
	buf.Reset()
	warnCalls, okCalls = 0, 0
	benchFreshCheck(&buf, warn, okf, db2, total+10, 0.10, 168*time.Hour)
	if warnCalls == 0 || !strings.Contains(buf.String(), "可能过期") {
		t.Fatalf("会话数明显增长应报警：\n%s", buf.String())
	}

	// 时间过期 → 报"过期"（即使语料没变）
	// 先睡一下：createdAt 是刚才写的，age 会是 0，用 1ms 的阈值会稳定失败（flaky）
	time.Sleep(5 * time.Millisecond)
	buf.Reset()
	warnCalls, okCalls = 0, 0
	benchFreshCheck(&buf, warn, okf, db2, total, 0.10, time.Millisecond)
	if warnCalls == 0 || !strings.Contains(buf.String(), "过期") {
		t.Fatalf("超时应有告警：\n%s", buf.String())
	}
}

// TestBenchSaveRecordsEffectiveTier 落库要记"这次实际用的档位"，不是库里的 meta。
//
// 守的是一次真实缺口：两档并排跑时 --save 以前记的是 meta.tier ——
// 两行撞成同一个 tier（后写的盖掉前写的），周报两列看着都跑过、体检里只剩一个档位。
func TestBenchSaveRecordsEffectiveTier(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	setPath := filepath.Join(dir, "needles.jsonl")
	if out, err := runCLI(t, "bench", "needles", "--db", dbPath, "--out", setPath,
		"--paths", "1", "--titles", "1", "--errors", "1", "--cmds", "1", "--nohit", "1"); err != nil {
		t.Fatalf("needles: %v\n%s", err, out)
	}
	// 库里的 meta 是 base（fixture 没写 meta.tier）→ pro 这轮必须靠 MNEMO_TIER 覆盖
	t.Setenv("MNEMO_TIER", "pro")
	out, err := runCLI(t, "bench", "eval", "--db", dbPath, "--set", setPath, "--save")
	if err != nil {
		t.Fatalf("eval pro: %v\n%s", err, out)
	}
	if !strings.Contains(out, "tier=pro") {
		t.Fatalf("应记实际档位 pro：\n%s", out)
	}
	t.Setenv("MNEMO_TIER", "base")
	out, err = runCLI(t, "bench", "eval", "--db", dbPath, "--set", setPath, "--save")
	if err != nil {
		t.Fatalf("eval base: %v\n%s", err, out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.LatestBenchResults()
	if err != nil {
		t.Fatal(err)
	}
	tiers := map[string]bool{}
	for _, r := range res {
		tiers[r.Tier] = true
	}
	if !tiers["base"] || !tiers["pro"] {
		t.Fatalf("两档成绩应各自留一行，实际 %v（%+v）", tiers, res)
	}
}

// TestDBCompactVacuumWithoutDeadTables 没死表也要能 VACUUM。
//
// 守的是一次真实踩空（2026-11-25 做 schema v2 时）：`db compact --vacuum` 在"没有零引用表"
// 时直接 return，于是 doctor 提示"跑 db compact --vacuum"、命令却什么都不做 ——
// 而"没有死表"恰恰是 squash 之后的常态（重建索引/删派生层的空洞跟死表无关）。
func TestDBCompactVacuumWithoutDeadTables(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 造空洞：写一批大行再删掉（SQLite 只把页丢进 freelist，文件不缩）
	if _, err := db.W().Exec(`CREATE TABLE _vac(x BLOB)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		if _, err := db.W().Exec(`INSERT INTO _vac(x) VALUES (?)`, strings.Repeat("x", 8192)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.W().Exec(`DELETE FROM _vac`); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := db.R().QueryRow(`PRAGMA freelist_count`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before == 0 {
		t.Skip("没造出 freelist，跳过")
	}
	db.Close()

	out, err := runCLI(t, "db", "compact", "--vacuum", "--db", dbPath)
	if err != nil {
		t.Fatalf("db compact --vacuum: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已 VACUUM") {
		t.Fatalf("没有死表时也必须照样 VACUUM：\n%s", out)
	}
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var after int
	if err := db2.R().QueryRow(`PRAGMA freelist_count`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after >= before {
		t.Fatalf("VACUUM 后 freelist 应显著下降：%d → %d", before, after)
	}
}

// TestDBCompactAlignsMetaVersion 库版本比二进制新时，`db compact` 要把**两个版本号**都对齐。
//
// 2026-11-26 真踩过：MCP 配置指向旧二进制（schema v14），它把库从 v3 升到 v4 并重建死表；
// 只对齐 PRAGMA 会让 meta.schema_version 继续写 4（两个版本号分裂）。
func TestDBCompactAlignsMetaVersion(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	if err := db.MetaSet("schema_version", "99"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	out, err := runCLI(t, "db", "compact", "--db", dbPath)
	if err != nil {
		t.Fatalf("compact: %v\n%s", err, out)
	}
	if !strings.Contains(out, "meta.schema_version") {
		t.Fatalf("应对齐 meta.schema_version：\n%s", out)
	}
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var uv int
	if err := db2.R().QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil {
		t.Fatal(err)
	}
	want := strconv.Itoa(store.SchemaVersion)
	if uv != store.SchemaVersion {
		t.Fatalf("user_version = %d，期望 %d", uv, store.SchemaVersion)
	}
	if got, err := db2.MetaGet("schema_version"); err != nil {
		t.Fatalf("MetaGet(schema_version): %v", err)
	} else if got != want {
		t.Fatalf("meta.schema_version = %q，期望 %s", got, want)
	}
}
