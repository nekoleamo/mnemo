package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// TestBenchInject 注入基线的输出契约：会话命中率 / 事实命中率 / 字节 / 条目数。
//
// 这条守的是"测的是线上那条路"：bench inject 走的是真的 `inject` 命令（子进程内
// 用同一个 rootCmd），不是复制一份渲染逻辑。
func TestBenchInject(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "inject.jsonl")
	rows := []map[string]any{
		{"q": "沙箱里跑构建脚本总失败", "expect_session": "01cli0000-aaaa-bbbb-cccc-dddddddddddd",
			"expect_facts": []string{"沙箱里跑构建脚本"}},
		{"q": "完全查不到的东西 zzq", "expect_session": ""}, // 空块：也算基线的一部分
	}
	f, err := os.Create(set)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		b, _ := json.Marshal(r)
		f.Write(append(b, '\n'))
	}
	f.Close()

	out, err := runCLI(t, "bench", "inject", "--db", dbPath, "--set", set, "--json")
	if err != nil {
		t.Fatalf("bench inject: %v\n%s", err, out)
	}
	var got struct {
		Summary map[string]any   `json:"summary"`
		Rows    []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("--json 不合法：%v\n%s", err, out)
	}
	if len(got.Rows) != 2 {
		t.Fatalf("应有 2 条：%d", len(got.Rows))
	}
	if !strings.Contains(got.Summary["session_hit"].(string), "1/1") {
		t.Fatalf("会话命中应为 1/1：%v", got.Summary["session_hit"])
	}
	if !strings.Contains(got.Summary["fact_hit"].(string), "1/1") {
		t.Fatalf("事实命中应为 1/1：%v", got.Summary["fact_hit"])
	}
	// 命中率与字节数都要能读出来（回归时靠这两个数判断"注入变差了没有"）
	if got.Summary["avg_bytes"].(float64) <= 0 {
		t.Fatalf("平均字节应 >0：%v", got.Summary["avg_bytes"])
	}
	// 文本输出也要有（人直接看的那种）
	out, err = runCLI(t, "bench", "inject", "--db", dbPath, "--set", set)
	if err != nil {
		t.Fatalf("文本输出: %v\n%s", err, out)
	}
	if !strings.Contains(out, "会话命中") || !strings.Contains(out, "事实命中") {
		t.Fatalf("文本输出缺指标：\n%s", out)
	}
}

// TestBenchInjectSaveAndTrend 注入基线要能落库、要有前后对比。
//
// 守的是一次真实空缺（§P1）：召回有 needles/复述/评委分，注入**一个数都没有** ——
// 改注入渲染（卡摘要、笔记优先、字节裁剪）全靠手感，改好改坏没人看得见。
func TestBenchInjectSaveAndTrend(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "inject.jsonl")
	body := `{"q":"沙箱里跑构建脚本总失败","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd","expect_facts":["沙箱里跑构建脚本"]}` + "\n"
	if err := os.WriteFile(set, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "inject", "--db", dbPath, "--set", set, "--save")
	if err != nil {
		t.Fatalf("bench inject --save: %v\n%s", err, out)
	}
	if !strings.Contains(out, "已落库") {
		t.Fatalf("应提示落库：\n%s", out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hist, err := db.InjectHistory()
	if err != nil || len(hist) != 1 {
		t.Fatalf("应落 1 条历史: %d err=%v", len(hist), err)
	}
	if hist[0].N != 1 || hist[0].SessionHit != 1 || hist[0].FactHit != 1 {
		t.Fatalf("落库内容不对：%+v", hist[0])
	}
	if hist[0].Set != set || hist[0].CreatedAt == 0 {
		t.Fatalf("应记录套集与时间：%+v", hist[0])
	}

	// 趋势：同套集上次事实命中 20/20，这次只 8/20（掉 12 条，远大于 ±2 带宽）→ doctor 必须报"变差"
	for _, hit := range []int{20, 8} {
		if err := db.SaveInjectRecord(store.InjectRecord{
			Set: set, Tier: "base", N: 20, SessionN: 20, SessionHit: hit, FactN: 20, FactHit: hit, AvgBytes: 600,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var buf strings.Builder
	warnCalls := 0
	warn := func(f string, a ...any) { warnCalls++; fmt.Fprintf(&buf, "WARN "+f+"\n", a...) }
	okf := func(f string, a ...any) { fmt.Fprintf(&buf, "OK "+f+"\n", a...) }
	injectFreshCheck(&buf, warn, okf, db)
	if warnCalls == 0 || !strings.Contains(buf.String(), "事实命中比上次低") {
		t.Fatalf("事实命中掉一半应报警：\n%s", buf.String())
	}
}

// TestDBSizeCheck 库该不该压实：只认"能回收的比例"，不认绝对大小。
//
// 为什么需要：forget --hard / 派生层重建 / doc 重索引都是 DELETE，SQLite 只把页丢进
// freelist，**文件不会缩**。项目里此前没有任何提示，库只涨不缩（本机 1.0 GB）。
func TestDBSizeCheck(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	collect := func() (string, int) {
		var buf strings.Builder
		warnCalls := 0
		warn := func(f string, a ...any) { warnCalls++; fmt.Fprintf(&buf, "WARN "+f+"\n", a...) }
		okf := func(f string, a ...any) { fmt.Fprintf(&buf, "OK "+f+"\n", a...) }
		dbSizeCheck(&buf, warn, okf, db)
		return buf.String(), warnCalls
	}

	// 小库：不该报警（跑 VACUUM 是白折腾）
	if _, warnCalls := collect(); warnCalls != 0 {
		t.Fatalf("小库不该提示压实：\n%s", collect2(t, db))
	}

	// 造一个大的 freelist：插一批行再删掉（空间不回收）
	if _, err := db.W().Exec(`CREATE TABLE IF NOT EXISTS _vac_probe(x BLOB)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := db.W().Exec(`INSERT INTO _vac_probe(x) VALUES (?)`, strings.Repeat("x", 4096)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.W().Exec(`DELETE FROM _vac_probe`); err != nil {
		t.Fatal(err)
	}
	text, warnCalls := collect()
	if warnCalls == 0 {
		t.Fatalf("freelist 占比高时应提示 vacuum：\n%s", text)
	}
	if !strings.Contains(text, "db compact --vacuum") {
		t.Fatalf("提示里要给出命令：\n%s", text)
	}
}

// collect2 只是给失败信息再取一次输出用（不影响判定）。
func collect2(t *testing.T, db *store.DB) string {
	t.Helper()
	var buf strings.Builder
	noop := func(string, ...any) {}
	dbSizeCheck(&buf, noop, noop, db)
	return buf.String()
}

// TestKeepForInject 注入门：宁缺毋滥，但英文查询放行跨语言通道。
//
// 守的是一次实测缺口：英文查询在 pro 档只能靠向量路找回（中文语料里英文很难字面命中），
// 而注入门默认只收词法命中 —— en-holdout 会话命中率被卡在 45%。放行向量后 72%。
// 中文查询（englishQuery=false）的判据一个字都不许变：纯语义不注入。
func TestKeepForInject(t *testing.T) {
	h := func(lanes ...string) retrieve.Hit { return retrieve.Hit{Lanes: lanes, Score: 1} }
	cases := []struct {
		name    string
		hit     retrieve.Hit
		en      bool
		minSc   float64
		lexical bool
		want    bool
	}{
		{"中文 + 词法命中", h("cjk"), false, 0.02, true, true},
		{"中文 + 只有向量（纯语义，不注入）", h("vector"), false, 0.02, true, false},
		{"中文 + 只有合成问（不注入）", h("synth"), false, 0.02, true, false},
		{"英文 + 只有向量（跨语言桥，注入）", h("vector"), true, 0.02, true, true},
		{"英文 + 只有合成问（预先写好的英文短语，注入）", h("synth"), true, 0.02, true, true},
		{"英文 + 分数太低（随机串的最近邻）", retrieve.Hit{Lanes: []string{"vector"}, Score: 0.015}, true, 0.02, true, false},
		{"文档尾永不注入", retrieve.Hit{Lanes: []string{"doc"}, Score: 1, Tail: true}, true, 0.02, true, false},
		{"关掉词法门后什么都能进", h("vector"), false, 0.02, false, true},
	}
	for _, c := range cases {
		if got := keepForInject(c.hit, c.en, c.minSc, c.lexical); got != c.want {
			t.Fatalf("%s：keepForInject=%v，期望 %v", c.name, got, c.want)
		}
	}
}

// TestBenchInjectRepeatMedian 重复跑取中位：注入度量本身会抖（pro 档向量超时静默降级，
// 实测同一份库 43/60 与 41/60 都出现过），单次快照会把噪声写成趋势（§68）。
func TestBenchInjectRepeatMedian(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "inject.jsonl")
	body := `{"q":"沙箱里跑构建脚本总失败","expect_session":"01cli0000-aaaa-bbbb-cccc-dddddddddddd","expect_facts":["沙箱里跑构建脚本"]}` + "\n"
	if err := os.WriteFile(set, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "bench", "inject", "--db", dbPath, "--set", set, "--repeat", "3", "--json")
	if err != nil {
		t.Fatalf("bench inject --repeat: %v\n%s", err, out)
	}
	var got struct {
		Summary map[string]any `json:"summary"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("--json 不合法：%v\n%s", err, out)
	}
	if got.Summary["runs"].(float64) != 3 {
		t.Fatalf("summary.runs 应为 3：%v", got.Summary["runs"])
	}
	if !strings.Contains(got.Summary["session_hit"].(string), "1/1") {
		t.Fatalf("取中位后会话命中应为 1/1：%v", got.Summary["session_hit"])
	}

	// 落库要标 Runs（doctor 靠它判断"这是中位，还是单次快照"）
	out, err = runCLI(t, "bench", "inject", "--db", dbPath, "--set", set, "--repeat", "3", "--save")
	if err != nil {
		t.Fatalf("--save: %v\n%s", err, out)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hist, err := db.InjectHistory()
	if err != nil || len(hist) != 1 {
		t.Fatalf("应落 1 条：%d err=%v", len(hist), err)
	}
	if hist[0].Runs != 3 || hist[0].Tier == "" {
		t.Fatalf("应记 runs=3 与实际档位：%+v", hist[0])
	}
}

// TestInjectTrendNoiseBand 趋势判定的噪声带宽：单次快照差 1~2 条不算回归。
func TestInjectTrendNoiseBand(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 30 条会话样本，先 28 命中，再 26 命中（少 2 条）→ 单次快照都在 ±2 内，不该报
	for _, hit := range []int{28, 26} {
		if err := db.SaveInjectRecord(store.InjectRecord{
			Set: "bench/golden/en-holdout.jsonl", Tier: "pro",
			N: 30, SessionN: 30, SessionHit: hit, FactN: 30, FactHit: hit, AvgBytes: 600,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var buf strings.Builder
	warnCalls := 0
	warn := func(f string, a ...any) { warnCalls++; fmt.Fprintf(&buf, "WARN "+f+"\n", a...) }
	okf := func(f string, a ...any) { fmt.Fprintf(&buf, "OK "+f+"\n", a...) }
	injectFreshCheck(&buf, warn, okf, db)
	if warnCalls != 0 {
		t.Fatalf("±2 条内不该报警：\n%s", buf.String())
	}

	// 再掉 4 条（26 → 22）→ 这是真回归，必须报
	if err := db.SaveInjectRecord(store.InjectRecord{
		Set: "bench/golden/en-holdout.jsonl", Tier: "pro",
		N: 30, SessionN: 30, SessionHit: 22, FactN: 30, FactHit: 22, AvgBytes: 600,
	}); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	warnCalls = 0
	injectFreshCheck(&buf, warn, okf, db)
	if warnCalls == 0 {
		t.Fatalf("掉 4 条应报警：\n%s", buf.String())
	}
}

// TestCardLinePrefersLead 注入首屏读 lead（schema v8 的独立列），没有 lead 时退回 digest。
//
// 为什么要这条：lead 的策略空间已经被量过（docs/bench-tuning.md §82，四种策略都没赢过
// "末尾回复首行"），但**读的是哪一列**必须钉死 —— 静默退回 digest 会让以后换策略时
// "改了没效果"这种排查重演。
func TestCardLinePrefersLead(t *testing.T) {
	c := store.Card{Lead: "首屏句在这里", Digest: "结论:digest 里的结论段 / 文件:a.go"}
	if got := cardLine(c); !strings.Contains(got, "首屏句") {
		t.Fatalf("该读 lead：%q", got)
	}
	c.Lead = ""
	if got := cardLine(c); !strings.Contains(got, "digest 里的结论段") {
		t.Fatalf("lead 为空时该退回 digest：%q", got)
	}
	// 超长 lead 要按 120 字裁（预算是硬约束）
	c.Lead = strings.Repeat("长", 300)
	if n := len([]rune(cardLine(c))); n > 121 {
		t.Fatalf("lead 没被裁到 120 字：%d", n)
	}
}

// TestInjectTrendDenominatorChange 分母变了不报"少 N 条"。
//
// 为什么守：2026-11-28 清完口径第一次跑，needles 注入从 651/660 变成 640/643 ——
// **比率其实从 99% 涨到 100%**，而 doctor 报的是"会话命中比上次少 11 条"。
// 假警报久了，人就不看这一栏了，那这套趋势机制等于白建。
func TestInjectTrendDenominatorChange(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	set := "needles-950"
	for _, r := range []store.InjectRecord{
		{Set: set, Tier: "pro", N: 660, SessionN: 660, SessionHit: 651, AvgBytes: 420},
		{Set: set, Tier: "pro", N: 643, SessionN: 643, SessionHit: 640, AvgBytes: 425},
	} {
		if err := db.SaveInjectRecord(r); err != nil {
			t.Fatal(err)
		}
	}
	var buf strings.Builder
	warnCalls := 0
	warn := func(f string, a ...any) { warnCalls++; fmt.Fprintf(&buf, "WARN "+f+"\n", a...) }
	okf := func(f string, a ...any) { fmt.Fprintf(&buf, "OK "+f+"\n", a...) }
	injectFreshCheck(&buf, warn, okf, db)
	if warnCalls != 0 {
		t.Fatalf("分母变了不该报退化：\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "分母变了") {
		t.Fatalf("应明说分母变了：\n%s", buf.String())
	}
}
