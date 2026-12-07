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
}

// TestConclusionSegmentCutsOnLabelOnly 结论段只按" / 标签:"切，不按第一个 " / "。
//
// 为什么守：digest 的段正文自己就带 " / "（`a / b` 这种并列、文件路径），老代码按
// 第一个 " / " 粗切，注入块里出现过 "...差点下结论说 ; 三件按 P2 → …" 这种断头句。
func TestConclusionSegmentCutsOnLabelOnly(t *testing.T) {
	in := "结论:`depends_on` / `related` 只收这两类 / 文件:a.go b.go / 命令:go test"
	got := conclusionSegment(in)
	if !strings.Contains(got, "只收这两类") {
		t.Fatalf("段正文里的 \" / \" 不该断句：%q", got)
	}
	if strings.Contains(got, "文件:") || strings.Contains(got, "命令:") {
		t.Fatalf("文件/命令段该被切掉：%q", got)
	}
	if en := conclusionSegment("Conclusion:settled / Files:a.go / Cmd:go test"); en != "settled" {
		t.Fatalf("英文标签没认：%q", en)
	}
}

// TestRenderInjectBudget 注入块按**名次**分预算：首条摘要长、后面短，总长不越界，
// 而且预算不够时**先砍摘要、不砍条目**（短 id 在表头里，会话命中靠它）。
func TestRenderInjectBudget(t *testing.T) {
	long := strings.Repeat("结论句；", 200)
	hits := []retrieve.Hit{
		{SessionID: "aaaaaaaa-1", Project: "p", Title: "会话一", Score: 0.5},
		{SessionID: "bbbbbbbb-2", Project: "p", Title: "会话二", Score: 0.4},
		{SessionID: "cccccccc-3", Project: "p", Title: "会话三", Score: 0.3},
	}
	cards := map[string]string{
		"aaaaaaaa-1": long, "bbbbbbbb-2": long, "cccccccc-3": long,
	}
	for _, budget := range []int{800, 1200} {
		out := renderInject(hits, injectPrefixEN, cards, nil, budget)
		if n := len(out); n > budget {
			t.Fatalf("预算 %d B 越界：%d B", budget, n)
		}
		for _, h := range hits {
			if !strings.Contains(out, shortSession(h.SessionID)) {
				t.Fatalf("预算 %d B 下丢了会话 id %s（应砍摘要、不砍条目）：\n%s", budget, h.SessionID, out)
			}
		}
		// 首条摘要应该比其余条长（名次分配）
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) < 4 {
			t.Fatalf("预算 %d B 下条目数不对：\n%s", budget, out)
		}
		first := len(lines[1])
		for _, l := range lines[2:] {
			if len(l) > first {
				t.Fatalf("首条摘要该最长（首条 %d B，特它 %d B）：\n%s", first, len(l), out)
			}
		}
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

// TestAlreadyInSnip 结论行与卡摘要重复时要跳过（35% 的结论行本来是白花字节）。
//
// 判据是**前 10 个字**而不是整句：卡摘要把结论拼成 " ; " 串联的长句、还会截断，
// 整句比中永远不成立。
func TestAlreadyInSnip(t *testing.T) {
	claim := "workbuddy-manager 是账号池运维面板，并非免费模型源"
	if !alreadyInSnip(claim, "已删：/tmp/wbm ; workbuddy-manager 是账号池运维面板，并非免费模型源 ; 好，不做了") {
		t.Fatal("摘要里已经写着这句结论，应当跳过")
	}
	if alreadyInSnip(claim, "已删：/tmp/wbm 和几个临时文件，36MB") {
		t.Fatal("摘要里没有这句结论，不该跳过")
	}
	if alreadyInSnip("太短了", "太短了") {
		t.Fatal("不足 10 字不做判据（容易误判）")
	}
}

// TestBenchInjectMatchesCLI `bench inject` 必须与 `inject` 输出**逐字节一致**。
//
// 判据来自 2026-12-01 的踩坑：bench 以前走 rootCmd() 跑 `inject`，那条路会 opportunistic
// spawn `maintain --force`，几十条查询并发打满 embedding 服务 → 向量路静默降级，
// 会话命中 45/58 → 1/58（看着像代码回归）。改成进程内调 runInjectQuery 之后，
// "测的就是线上那条路"这件事**必须由测试守着**，否则两条路迟早分叉（渲染、门、首行语言）。
func TestBenchInjectMatchesCLI(t *testing.T) {
	dbPath, _ := fixtureDB(t)
	dir := t.TempDir()
	set := filepath.Join(dir, "inject.jsonl")
	qs := []string{"沙箱里跑构建脚本总失败", "sandbox.sh 构建产物缺少导出符号", "完全查不到的东西 zzq"}
	var body strings.Builder
	for _, q := range qs {
		b, _ := json.Marshal(map[string]any{"q": q})
		body.Write(append(b, '\n'))
	}
	if err := os.WriteFile(set, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI(t, "bench", "inject", "--db", dbPath, "--set", set, "--json")
	if err != nil {
		t.Fatalf("bench inject: %v\n%s", err, out)
	}
	var got struct {
		Rows []struct {
			Q   string `json:"q"`
			Got string `json:"got"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("--json 不合法：%v\n%s", err, out)
	}
	if len(got.Rows) != len(qs) {
		t.Fatalf("应有 %d 条：%d", len(qs), len(got.Rows))
	}
	for _, r := range got.Rows {
		want, err := runCLI(t, "inject", "--db", dbPath, "--", r.Q)
		if err != nil {
			t.Fatalf("inject %q: %v\n%s", r.Q, err, want)
		}
		if want != r.Got {
			t.Fatalf("bench inject 与 CLI inject 不一致（%q）\nCLI   : %q\nbench : %q", r.Q, want, r.Got)
		}
	}
}

// TestInjectJSONMatchesText  `inject --json` 与文本路径必须是**同一批** kept。
//
// 为什么要有这条（2026-12-06）：所有下游探针（自检、候选池上限实验）以前只能从渲染后的
// 文本里正则抠短 id（`· 01abcdef：`）—— 渲染格式一改就静默失效，而那种失效表现为
// "探针报告 0 命中"，看不出是格式问题。这条用例把"两条路的身份必须一致"钉住。
func TestInjectJSONMatchesText(t *testing.T) {
	dbPath, _ := fixtureDB(t)

	text, err := runCLI(t, "inject", "沙箱里跑构建脚本总失败", "--db", dbPath)
	if err != nil {
		t.Fatalf("inject: %v\n%s", err, text)
	}
	out, err := runCLI(t, "inject", "沙箱里跑构建脚本总失败", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("inject --json: %v\n%s", err, out)
	}
	var got injectJSON
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("JSON 解析失败: %v\n%s", err, out)
	}
	if got.Empty != (len(strings.TrimSpace(text)) == 0) {
		t.Fatalf("empty 与文本路径不一致：empty=%v 文本=%q", got.Empty, text)
	}
	if got.Bytes != len(text) {
		t.Fatalf("bytes 应是整块渲染后的字节数：%d vs %d", got.Bytes, len(text))
	}
	if got.Kept != len(got.Items) {
		t.Fatalf("kept 应等于 items 条数：%d vs %d", got.Kept, len(got.Items))
	}
	// 文本里出现的每个短 id 都必须是 items 里的某个会话（笔记是 note:<id>，不在文本里带短 id）
	for _, it := range got.Items {
		if it.Source == "session" && it.SessionID != "" && !strings.Contains(text, it.SessionID[:8]) {
			t.Fatalf("item 的会话 %s 没出现在文本里: %q", it.SessionID[:8], text)
		}
		if it.Source == "note" && it.NoteID == 0 {
			t.Fatalf("笔记条目的 note_id 不该是 0: %+v", it)
		}
	}

	// 空块：一条都没有时也要给出合法结构（调用方不必先判空）
	emptyOut, err := runCLI(t, "inject", "zzq完全查不到的串zzq", "--db", dbPath, "--json")
	if err != nil {
		t.Fatalf("inject --json（空）: %v\n%s", err, emptyOut)
	}
	var e injectJSON
	if err := json.Unmarshal([]byte(emptyOut), &e); err != nil {
		t.Fatalf("空块 JSON 解析失败: %v\n%s", err, emptyOut)
	}
	if e.Items == nil {
		t.Fatal("items 应是空数组而不是 null（脚本要能直接 .items[]）")
	}
	if e.Empty != (len(e.Items) == 0) {
		t.Fatalf("empty 与 items 不一致: %+v", e)
	}
}

// TestInjectJudgeRecordedAndGuarded 判官口径要落库、要被体检报出来、判官换尺子时不许直接比涨跌。
//
// 为什么单独一条（2026-12-07）：字面口径量的是逐字子串，卡摘要一改写就把"模型其实读到了"
// 记成漏（同一块 43% vs 语义 71%）。两个数都要能被看见；而换判官等于换尺子 ——
// 直接报"跌了 X 条"是假警。2026-12-08 又进一步：判官自己抖 ±2~±3，**连"同一把尺子少 3 条"
// 也不报警了**，只报数值（见 benchfresh.go 里那段说明）。
func TestInjectJudgeRecordedAndGuarded(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mnemo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const set = "bench/golden/en-facts-v2.jsonl"
	// ① 落库带判官字段
	if err := db.SaveInjectRecord(store.InjectRecord{
		Set: set, Tier: "pro", N: 58, SessionN: 58, SessionHit: 44,
		FactN: 58, FactHit: 25, JudgeN: 58, JudgeHit: 41,
		JudgeCmd: "free-batch.py --model bailian/qwen3.8-flash", AvgBytes: 1092,
	}); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	warnCalls := 0
	warn := func(f string, a ...any) { warnCalls++; fmt.Fprintf(&buf, "WARN "+f+"\n", a...) }
	okf := func(f string, a ...any) { fmt.Fprintf(&buf, "OK "+f+"\n", a...) }
	injectFreshCheck(&buf, warn, okf, db)
	if !strings.Contains(buf.String(), "语义判官 41/58") {
		t.Fatalf("体检应报语义判官：\n%s", buf.String())
	}

	// ② 同一把尺子、语义掉 3 条：**不报警**，数值照旧显示（2026-12-08 拍板）
	if err := db.SaveInjectRecord(store.InjectRecord{
		Set: set, Tier: "pro", N: 58, SessionN: 58, SessionHit: 44,
		FactN: 58, FactHit: 25, JudgeN: 58, JudgeHit: 38,
		JudgeCmd: "free-batch.py --model bailian/qwen3.8-flash", AvgBytes: 1092,
	}); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	warnCalls = 0
	injectFreshCheck(&buf, warn, okf, db)
	if warnCalls != 0 {
		t.Fatalf("判官自己抖 ±2~±3，少 3 条不该当回归报警：\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "语义判官 38/58") {
		t.Fatalf("判官数值仍要显示：\n%s", buf.String())
	}

	// ③ 换了判官（尺子变了）→ 只提示不可比，不报跌
	if err := db.SaveInjectRecord(store.InjectRecord{
		Set: set, Tier: "pro", N: 58, SessionN: 58, SessionHit: 44,
		FactN: 58, FactHit: 25, JudgeN: 58, JudgeHit: 20,
		JudgeCmd: "free-batch.py --model aiping/Qwen3.5-Flash", AvgBytes: 1092,
	}); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	warnCalls = 0
	injectFreshCheck(&buf, warn, okf, db)
	if warnCalls != 0 || !strings.Contains(buf.String(), "判官换了") {
		t.Fatalf("换判官不该报跌、应提示不可比：\n%s", buf.String())
	}

	// ④ 判官分母变了（免费档限流：58 条 → 37 条）：按条数比会报"掉 17 条"，必须走不可比分支
	if err := db.SaveInjectRecord(store.InjectRecord{
		Set: set, Tier: "pro", N: 58, SessionN: 58, SessionHit: 44,
		FactN: 58, FactHit: 25, JudgeN: 37, JudgeHit: 24, JudgeSkipped: 21,
		JudgeCmd: "free-batch.py --model aiping/Qwen3.5-Flash", AvgBytes: 1092,
	}); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	warnCalls = 0
	injectFreshCheck(&buf, warn, okf, db)
	if warnCalls != 0 || !strings.Contains(buf.String(), "判官分母变了") {
		t.Fatalf("判官分母变了应走不可比分支（不报跌）：\n%s", buf.String())
	}
}
