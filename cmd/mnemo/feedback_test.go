package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestInjectWritesFeedback 注入要记账（追加 feedback.jsonl，不碰库）。
//
// 这条守的是闭环的入口：没有这条记账，"零命中 / 被反复问"两套分析全是空的。
// 同时也钉住"不写库"：inject 是只读打开，靠追加文件而不是抢写锁。
func TestInjectWritesFeedback(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	fb := filepath.Join(filepath.Dir(dbPath), "feedback.jsonl")
	_ = os.Remove(fb)
	if _, err := runCLI(t, "inject", "沙箱里跑构建脚本总失败", "--db", dbPath, "--min-score", "0"); err != nil {
		t.Fatalf("inject: %v", err)
	}
	raw, err := os.ReadFile(fb)
	if err != nil {
		t.Fatalf("应追加 feedback.jsonl：%v", err)
	}
	if !strings.Contains(string(raw), `"kind":"inject"`) || !strings.Contains(string(raw), "沙箱里跑构建脚本总失败") {
		t.Fatalf("记账内容不对：\n%s", raw)
	}
	// 关掉：不写
	_ = os.Remove(fb)
	t.Setenv("MNEMO_FEEDBACK", "0")
	if _, err := runCLI(t, "inject", "沙箱里跑构建脚本总失败", "--db", dbPath, "--min-score", "0"); err != nil {
		t.Fatalf("inject2: %v", err)
	}
	if _, err := os.Stat(fb); !os.IsNotExist(err) {
		t.Fatalf("MNEMO_FEEDBACK=0 不该记账：%v", err)
	}
}

// TestFeedbackCommand 反馈命令：落库 + 摘要（零命中查询能被列出来）。
func TestFeedbackCommand(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	// 造两条反馈：一条零命中、一条有命中且重复两次
	fb := filepath.Join(filepath.Dir(dbPath), "feedback.jsonl")
	_ = os.Remove(fb)
	for _, q := range []string{"库里根本没有的事", "沙箱构建", "沙箱构建"} {
		zero := 0
		if q == "库里根本没有的事" {
			zero = 0
		} else {
			zero = 2
		}
		if _, err := runCLI(t, "inject", q, "--db", dbPath, "--min-score", "0"); err != nil {
			t.Fatalf("inject %q: %v", q, err)
		}
		_ = zero
	}
	// 零命中那条：fixture 里查不到，注入输出为空（但仍记账）
	out, err := runCLI(t, "feedback", "--db", dbPath, "--drain")
	if err != nil {
		t.Fatalf("feedback: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已落库") {
		t.Fatalf("应报落库条数：\n%s", out)
	}
	if !strings.Contains(out, "注入 3 次") {
		t.Fatalf("应统计 3 次注入：\n%s", out)
	}
	if !strings.Contains(out, "沙箱构建") {
		t.Fatalf("应列出被反复问的查询：\n%s", out)
	}
	if !strings.Contains(out, "库里根本没有的事") {
		t.Fatalf("应列出零命中查询：\n%s", out)
	}
}

// TestAdoptFunnelShape 六级漏斗必须六级都在，且每级写明"掉多少/为什么掉"。
//
// 这条守的是 2026-12-06 的可读性问题：以前只有一行 "注入 124 · 带归属 44 · 不可判定 4"，
// 读的人会以为"模型不用记忆"，而真因是大部分注入结构上判不了（会话没进索引 / 没判别片段）。
func TestAdoptFunnelShape(t *testing.T) {
	st := store.AdoptStats{
		Injects: 124, WithSession: 44, NotIndexed: 27, WithKeys: 12, NoLater: 4, Adopted: 0,
	}
	var buf strings.Builder
	printAdoptFunnel(&buf, st, 7)
	out := buf.String()
	for _, want := range []string{
		"注入总数", "带会话归属", "会话已索引", "带判别片段", "有新事件", "采纳",
		"124", "44", "17", "12", "8", "0",
		"KPI 覆盖率", "未索引 27/44 = 61%", "采纳率 0 / 8 = 0%",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("漏斗缺 %q：\n%s", want, out)
		}
	}
	// 每级都要有"为什么掉"的说明，不能只给数字
	if strings.Count(out, "—") < 2 && !strings.Contains(out, "钩子 v4 之前") {
		t.Fatalf("每级应写明掉的原因：\n%s", out)
	}
	// 分母为 0 时不许出 NaN/0/0
	var zero strings.Builder
	printAdoptFunnel(&zero, store.AdoptStats{Injects: 5, WithSession: 0}, 7)
	if strings.Contains(zero.String(), "NaN") || strings.Contains(zero.String(), "%!") {
		t.Fatalf("空数据不能打印 NaN/格式化错误：\n%s", zero.String())
	}
}

// TestAdoptReindex 阶段 2（2026-12-17）：`feedback adopt` 的 --reindex 开关。
//
// 钉三件事：
//  1. 不带 --reindex = 纯统计，**零写**（事件数/会话数/采集游标一字不动）；
//  2. 会话事件后补进库 → 未索引掉到 0、可判定计数上升（这一档以前只能看着它涨）；
//  3. 补进来的会话里若真的复述了注入片段，采纳数跟着上来（判定链整条是通的）。
func TestAdoptReindex(t *testing.T) {
	dbPath, sessionsRoot := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "01feed00-0000-4000-8000-000000000001"
	// 一条"注入过、但那个会话根本不在库里"的记录（ts 往前推 10 分钟，绕开 --min-age）
	ts := store.NowMS() - 10*60*1000
	items := `{"sids":["01cli0000-aaaa-bbbb-cccc-dddddddddddd"],"keys":["沙箱里跑构建脚本总失败"]}`
	if _, err := db.W().Exec(`INSERT INTO inject_log(session_id, ts, hook, bytes, items_json)
		VALUES(?1, ?2, 'per_turn', 60, ?3)`, sid, ts, items); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "feedback", "adopt", "--db", dbPath, "--days", "3650", "--min-age", "0", "--hook", "per_turn")
	if err != nil {
		t.Fatalf("adopt: %v\n%s", err, out)
	}
	if !strings.Contains(out, "未索引 1/1 = 100%") {
		t.Fatalf("这条注入本该落在「未索引」档：\n%s", out)
	}
	if !strings.Contains(out, "--reindex") {
		t.Fatalf("未索引 > 0 时要提示可以补采：\n%s", out)
	}

	// ① 零写断言：不带 --reindex 再跑一次，库的规模与游标不许变
	before := dbSize(t, dbPath)
	if out, err := runCLI(t, "feedback", "adopt", "--db", dbPath, "--days", "3650", "--min-age", "0"); err != nil {
		t.Fatalf("adopt2: %v\n%s", err, out)
	}
	if after := dbSize(t, dbPath); after != before {
		t.Fatalf("不带 --reindex 不该写库：\nbefore=%s\nafter =%s", before, after)
	}

	// ② 把那个会话的 transcript 补进源根（模拟"会话事件后补进库"）
	root := filepath.Join(sessionsRoot, "--tmp-proj--")
	line1 := `{"type":"session","version":"1","id":"` + sid + `","timestamp":` + itoa(ts+60000) + `,"cwd":"/tmp/proj"}`
	line2 := `{"type":"message","timestamp":` + itoa(ts+61000) + `,"message":{"role":"assistant","timestamp":` +
		itoa(ts+61000) + `,"content":[{"type":"text","text":"结论先说：沙箱里跑构建脚本总失败 要靠 tools/sandbox.sh"}]}}`
	name := filepath.Join(root, "2026-12-17T00-00-00-000Z_"+sid+".jsonl")
	if err := os.WriteFile(name, []byte(line1+"\n"+line2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "feedback", "adopt", "--db", dbPath, "--days", "3650", "--min-age", "0",
		"--hook", "per_turn", "--reindex")
	if err != nil {
		t.Fatalf("adopt --reindex: %v\n%s", err, out)
	}
	if !strings.Contains(out, "预索引完成") {
		t.Fatalf("--reindex 要报告补采结果：\n%s", out)
	}
	if strings.Contains(out, "未索引 1/1") {
		t.Fatalf("补采后未索引应归零：\n%s", out)
	}
	if !strings.Contains(out, "采纳率 1 / 1 = 100%") {
		t.Fatalf("补进来的事件里有判别片段，应判为采纳：\n%s", out)
	}
}

// TestAdoptReindexJSONSignals `--json --reindex` 的非人类出口：坏文件进 bad_files，
// 且「没跑 --reindex」（null）与「跑过但无坏文件」（[]）可区分。
func TestAdoptReindexJSONSignals(t *testing.T) {
	dbPath, sessionsRoot := fixtureDB(t)

	out, err := runCLI(t, "feedback", "adopt", "--db", dbPath, "--days", "3650", "--min-age", "0", "--json")
	if err != nil {
		t.Fatalf("adopt --json: %v\n%s", err, out)
	}
	var plain map[string]any
	if err := json.Unmarshal([]byte(out), &plain); err != nil {
		t.Fatalf("adopt --json 不是纯 JSON: %v\n%s", err, out)
	}
	if v, ok := plain["reindexed"]; !ok || v != false {
		t.Fatalf("没跑 --reindex 时 reindexed 应为 false: %v", plain["reindexed"])
	}
	if v, ok := plain["bad_files"]; !ok || v != nil {
		t.Fatalf("没跑 --reindex 时 bad_files 应为显式 null: %v", plain["bad_files"])
	}

	// 悬空软链：Stat 失败计入 BadFiles（不改游标），走 badFileWarnings 出口
	bad := filepath.Join(sessionsRoot, "bad-01.jsonl")
	if err := os.Symlink(filepath.Join(sessionsRoot, "不存在"), bad); err != nil {
		t.Fatal(err)
	}
	out, err = runCLI(t, "feedback", "adopt", "--db", dbPath, "--days", "3650", "--min-age", "0", "--json", "--reindex")
	if err != nil {
		t.Fatalf("adopt --json --reindex: %v\n%s", err, out)
	}
	var res struct {
		Reindexed       bool     `json:"reindexed"`
		BadFiles        []string `json:"bad_files"`
		PreindexErrors  []string `json:"preindex_errors"`
		PreindexSkipped []string `json:"preindex_skipped"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("adopt --json --reindex 不是纯 JSON: %v\n%s", err, out)
	}
	if !res.Reindexed {
		t.Fatalf("跑了 --reindex 应标 reindexed=true: %s", out)
	}
	if !strings.Contains(strings.Join(res.BadFiles, "|"), "坏文件 1") {
		t.Fatalf("坏文件信号必须进 bad_files: %v\n%s", res.BadFiles, out)
	}
	if len(res.PreindexErrors) != 0 {
		t.Fatalf("正常预索引不该有 preindex_errors: %v", res.PreindexErrors)
	}
	if !strings.Contains(out, `"bad_files": [`) || !strings.Contains(out, `"preindex_errors": []`) {
		t.Fatalf("跑过 --reindex 时信号字段应是显式数组（不是 null/缺省）:\n%s", out)
	}
}

// TestAdoptReindexJSONErrors 预索引失败在 --json 模式下不能静默：
// 单源 runIndexSource 失败 + NotIndexedSessions/SourcesAll 失败都要落进 preindex_errors。
func TestAdoptReindexJSONErrors(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 登记一个 jsonl 源但不给可用适配器 id → runIndexSource 报「暂不支持的源」
	if err := db.UpsertSource(store.Source{ID: "bogus", Kind: "jsonl", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "feedback", "adopt", "--db", dbPath, "--days", "3650", "--min-age", "0", "--json", "--reindex")
	if err != nil {
		t.Fatalf("adopt --json --reindex: %v\n%s", err, out)
	}
	var res struct {
		PreindexErrors []string `json:"preindex_errors"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("adopt --json --reindex 不是纯 JSON: %v\n%s", err, out)
	}
	joined := strings.Join(res.PreindexErrors, "|")
	if !strings.Contains(joined, "暂不支持的源") || !strings.Contains(joined, "bogus") {
		t.Fatalf("单源索引失败必须进 preindex_errors: %v\n%s", res.PreindexErrors, out)
	}

	// 读未索引会话失败：关库后直接调 runAdoptReindex，asJSON 时 out 不写人类文本但错误要返回
	dbClosed, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbClosed.Close(); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	r1 := runAdoptReindex(dbClosed, &buf, true, 0, "")
	if !strings.Contains(strings.Join(r1.Errors, "|"), "读未索引会话失败") {
		t.Fatalf("NotIndexedSessions 失败要进 Errors: %v", r1.Errors)
	}
	if buf.Len() != 0 {
		t.Fatalf("asJSON 时不该往 out 写人类文本: %q", buf.String())
	}

	// 读采集源登记失败：删掉 sources 表（NotIndexedSessions 仍能跑）
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if _, err := db2.W().Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := db2.W().Exec(`DROP TABLE sources`); err != nil {
		t.Fatal(err)
	}
	var buf2 strings.Builder
	r2 := runAdoptReindex(db2, &buf2, true, 0, "")
	if !strings.Contains(strings.Join(r2.Errors, "|"), "读采集源登记失败") {
		t.Fatalf("SourcesAll 失败要进 Errors: %v", r2.Errors)
	}
	if buf2.Len() != 0 {
		t.Fatalf("asJSON 时不该往 out 写人类文本: %q", buf2.String())
	}
}

// TestSetupFirstIndexBadFileWarning setup 首索引遇坏文件：人类输出打印、--json 进 warnings。
func TestSetupFirstIndexBadFileWarning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_AUTODETECT", "0")
	dbPath := filepath.Join(home, "db", "mnemo.db")
	sess := filepath.Join(home, "sessions")
	if err := os.MkdirAll(sess, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", sess, "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	// 悬空软链：首索引 Stat 失败计入 BadFiles（游标不动，下一轮重试）
	if err := os.Symlink(filepath.Join(sess, "不存在"), filepath.Join(sess, "bad-01.jsonl")); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "setup", "--db", dbPath, "--no-mcp", "--no-hook")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if !strings.Contains(out, "坏文件 1") {
		t.Fatalf("setup 人类输出应打印坏文件告警:\n%s", out)
	}

	cmd := rootCmd()
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs([]string{"setup", "--db", dbPath, "--json", "--no-mcp", "--no-hook"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --json: %v\n%s", err, errBuf.String())
	}
	var rep setupReport
	if err := json.Unmarshal(outBuf.Bytes(), &rep); err != nil {
		t.Fatalf("setup --json 不是纯 JSON: %v\n%s", err, outBuf.String())
	}
	if !strings.Contains(strings.Join(rep.Warnings, "|"), "坏文件 1") {
		t.Fatalf("setup --json 的 warnings 必须带坏文件告警: %v\n%s", rep.Warnings, outBuf.String())
	}
}

// dbSize 库的"写没被动过"指纹：会话数 / 事件数 / 采集游标内容。
func dbSize(t *testing.T, dbPath string) string {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var sess, ev int
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sess); err != nil {
		t.Fatal(err)
	}
	if err := db.R().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&ev); err != nil {
		t.Fatal(err)
	}
	var cur string
	if err := db.R().QueryRow(`SELECT COALESCE(GROUP_CONCAT(id || '=' || COALESCE(cursor_json,'') ||
		'|' || COALESCE(last_ok_at,0) ORDER BY id), '-') FROM sources`).Scan(&cur); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("sessions=%d events=%d cursor=%s", sess, ev, cur)
}

// TestAdoptZeroInjectsKeepsNoteSections 零注入时文本路径也要出 usage / zero-open 与 near-miss
// 两节（docs 承诺、--json 一直带；旧版早退把两节静默吞掉，文本与 JSON 两套口径）。
func TestAdoptZeroInjectsKeepsNoteSections(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "zero.db")
	if out, err := runCLI(t, "init", "--db", dbPath, "--pi-root", "", "--claude-root", ""); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	out, err := runCLI(t, "feedback", "adopt", "--db", dbPath, "--days", "14")
	if err != nil {
		t.Fatalf("adopt: %v\n%s", err, out)
	}
	for _, want := range []string{
		"近 14 天没有注入记录",
		"近 30 天 per-note 使用", "zero-open 清单",
		"near-miss 直方图",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("零注入文本路径缺少 %q：\n%s", want, out)
		}
	}
}
