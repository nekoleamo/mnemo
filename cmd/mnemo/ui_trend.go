package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// M3 尾巴：评测趋势（`/trend`）。
//
// 两个来源，职责不同，别混：
//   - **落库成绩**（表 `bench_results`，每套集每档位只留最近一次）：`bench eval --save` 写。
//     界面用它显示"现在的成绩 + 还代不代表现状"，判定口径与 `mnemo doctor` 共用 benchScore.Stale。
//   - **历史趋势**（`$MNEMO_HOME/trend/bench.jsonl`，每次 --save 追加一行）：`store.AppendBenchTrend` 写。
//     界面用它画"hit@1 这一路是怎么走的"（▁▂▃▄▅▆▇█ 火花线，不引图表库）。
//
// 界面**不跑评测**：一次 bench eval 几十秒到几分钟，属于"界面触发长任务"那一类
// （与 `note refine` / `model test` 同一档），要单独立授权与超时才做。页面只给可复制的命令。

// trendTailMax 最多读趋势文件的尾部多少行（文件是无界追加的，界面得有个上限）。
const trendTailMax = 400

// 界面「跑一次 bench」的两个常量。
const (
	// uiBenchStuckAfter 开始后多久还没有新成绩，就当它失败/卡住了。
	// 单集参考耗时 20–40 s（needles-950 707 条，p50 11 ms），15 分钟足够慢三倍以上；
	// 再长只会让"卡住了"这件事更晚被发现。
	uiBenchStuckAfter = 15 * time.Minute
	// uiBenchSetDir 白名单目录：与命令行同一个相对口径（当前工作目录下的 bench/golden）。
	uiBenchSetDir = "bench/golden"
	// uiBenchRefreshSeconds 评测进行中时 /trend 的自动刷新间隔。
	// 为什么 15 s：单集 20–40 s，刷新太快只是白跑模板，太慢又看不出进展。
	uiBenchRefreshSeconds = 15
	// metaUIBench 界面"跑一次评测"的任务记录（开始时间 + 套集）。
	metaUIBench = "ui_bench_job"
)

// spawnBenchFn 是 spawnSelf 的间接层（与 spawnMaintFn 同理）：
// 测试里换成"记一笔"的假实现 —— 真 spawn 会 exec 测试二进制自己，等于递归跑整套测试。
var spawnBenchFn = spawnSelf

// 过期判定的两个阈值，跟 `mnemo doctor` 的默认值（--derived-gap 0.1 / --derived-stale-hours 168）一致。
// 判定逻辑本身在 benchScore.Stale（doctor 与界面共用一份），这里只是把默认值也拿一处放。
const (
	uiDerivedGap        = 0.1
	uiDerivedStaleHours = 168
)

// trendLine 一行趋势历史（字段与 store.BenchTrend 一致；这里单独定义是因为界面只读、不写，
// 而且文件是弱结构的 —— 手改/半截行都可能出现，解析要能跳过坏行）。
type trendLine struct {
	At       string  `json:"at"`
	Set      string  `json:"set"`
	Tier     string  `json:"tier"`
	Mode     string  `json:"mode"`
	Score    string  `json:"score"` // "hit1/hit3/hit8"
	N        int     `json:"n"`
	MRR      float64 `json:"mrr"`
	R8       float64 `json:"r8"`
	R8Set    bool    `json:"r8_set"`
	Project  string  `json:"project"`
	Sessions int     `json:"sessions"`
}

// uiTrend 评测趋势页的数据。
type uiTrend struct {
	Rows        []uiTrendRow   `json:"rows"`    // 落库的最新成绩（每套集每档位一行）
	Sparks      []uiTrendSpark `json:"sparks"`  // hit@1 的火花线（来自 trend/bench.jsonl）
	History     []uiTrendDay   `json:"history"` // 历史成绩行（新的在前）
	HistoryPath string         `json:"history_path"`
	HistoryNote string         `json:"history_note,omitempty"` // 文件缺失/坏了/跳过的行数
	SessionsNow int            `json:"sessions_now"`
	/* 判定口径的一句话说明（与 doctor 同一套数字），模板里直接显示。 */
	VerdictNote string `json:"verdict_note"`

	/* ---- 「跑一次 bench」：候选套集 + 上一次/正在跑的状态 ---- */
	Sets      []uiBenchSet `json:"bench_sets"`
	BenchNote string       `json:"bench_note,omitempty"`
	BenchKind string       `json:"bench_state,omitempty"` // "" | running | done | stuck
}

// uiBenchSet 一个可跑的套集（白名单来自 bench/golden/*.jsonl，不接受界面传路径）。
type uiBenchSet struct {
	Base    string `json:"base"`  // needles-950.jsonl
	Short   string `json:"short"` // needles-950
	Confirm string `json:"-"`     // 确认页地址
}

// uiBenchJob meta 里记的"上次/正在跑的评测"。
//
// 只记开始时间与套集：完成不靠子进程写标记（它可能崩在写之前），
// 而靠"bench_results 里出现了比 uiBenchAt 更新的成绩"这个客观证据。
type uiBenchJob struct {
	At  int64  `json:"at"`
	Set string `json:"set"` // 绝对路径（白名单拼出来的）
}

// uiTrendRow 一条落库成绩 + 是否过期。
type uiTrendRow struct {
	Name       string  `json:"name"`
	Set        string  `json:"set"`
	Tier       string  `json:"tier"`
	N          int     `json:"n"`
	Hit1       int     `json:"hit1"`
	Hit3       int     `json:"hit3"`
	Hit8       int     `json:"hit8"`
	MRR        float64 `json:"mrr"`
	P50MS      int     `json:"p50_ms"`
	P95MS      int     `json:"p95_ms"`
	R8         float64 `json:"r8"` // 多证据覆盖率（v16）；HasR8=false 时模板不显示
	HasR8      bool    `json:"has_r8"`
	Project    string  `json:"project"` // 评测口径（v17；空 = 旧 bench 口径）
	SessionsAt int     `json:"sessions_at"`
	When       string  `json:"when"`
	// Cross 这条成绩是「另一代次」（语料或 embedding 口径与当前活库对不上）。
	// 与 doctor 读同一个 benchScore.cross；跨代次的措辞由 Stale 的 Note 统一给，
	// 这一位只供模板渲染行上的标签，让 /trend 与 doctor 不再一个说跨代一个不吭声。
	Cross bool   `json:"cross,omitempty"`
	Level string `json:"level"` // ok | gap | age
	Note  string `json:"note"`
}

// uiTrendSpark 一套集的 hit@1 走势（base/pro 两条火花线）。
type uiTrendSpark struct {
	Name      string `json:"name"`
	BaseSpark string `json:"base_spark"`
	ProSpark  string `json:"pro_spark"`
	BaseLast  string `json:"base_last"`
	ProLast   string `json:"pro_last"`
	// BaseSpan/ProSpan 这段走势的数值跨度（"651–655"）。
	// 必须有：火花线是**组内归一**的，655→651 的小波动会被画得像悬崖，
	// 旁边给出真实跨度才不会被误读成"塌了"。
	BaseSpan string `json:"base_span,omitempty"`
	ProSpan  string `json:"pro_span,omitempty"`
	Points   int    `json:"points"`
}

// uiTrendDay 一条历史成绩（模板直接显示，缺数据就是空串）。
type uiTrendDay struct {
	At       string  `json:"at"`
	Set      string  `json:"set"`
	Tier     string  `json:"tier"`
	Score    string  `json:"score"`
	N        int     `json:"n"`
	MRR      float64 `json:"mrr"`
	R8       float64 `json:"r8,omitempty"`
	R8Set    bool    `json:"r8_set,omitempty"`
	Sessions int     `json:"sessions"`
}

// trendVM 组装趋势页。
func (s *uiServer) trendVM() (uiTrend, error) {
	counts, err := s.db.CountsNow()
	if err != nil {
		return uiTrend{}, err
	}
	vm := uiTrend{
		Rows:        []uiTrendRow{},
		Sparks:      []uiTrendSpark{},
		History:     []uiTrendDay{},
		SessionsNow: int(counts.Sessions),
		HistoryPath: filepath.Join(dataRoot(), "trend", "bench.jsonl"),
		VerdictNote: "会话数变化超过 10%、或距上次跑超过 7 天，就算过期；另一代次（语料/embedding 口径对不上）的成绩不拿会话数比、只看年龄（与 mnemo doctor 同一套判据）",
	}
	now := time.Now().UnixMilli()
	scores, err := benchScores(s.db)
	if err != nil {
		return vm, err
	}
	for _, sc := range scores {
		// 跨代次闸门在成绩行上（benchScores 用活库算好 sc.cross，见 benchScore 字段注释）：
		// 这里与 doctor 调的是同一个 Stale，不再自己判 cross —— 2026-12-29 审查 medium 的分叉就是从这来的。
		level, note := sc.Stale(int(counts.Sessions), uiDerivedGap, time.Duration(uiDerivedStaleHours)*time.Hour, now)
		vm.Rows = append(vm.Rows, uiTrendRow{
			Name: sc.Name(), Set: sc.Set, Tier: sc.Tier,
			N: sc.Tot.N, Hit1: sc.Tot.Hit1, Hit3: sc.Tot.Hit3, Hit8: sc.Tot.Hit8,
			MRR: sc.Tot.MRR, P50MS: sc.Tot.P50MS, P95MS: sc.Tot.P95MS,
			R8: sc.Tot.R8, HasR8: sc.Tot.R8Set, Project: sc.Tot.Project,
			SessionsAt: sc.SessionsAt, When: agoText(sc.CreatedAt),
			Cross: sc.cross, Level: level, Note: note,
		})
	}
	// 「跑一次 bench」的候选与状态
	vm.Sets, vm.BenchNote = nil, ""
	for _, b := range uiBenchSets() {
		vm.Sets = append(vm.Sets, uiBenchSet{Base: b, Short: trimJSONL(b), Confirm: "/trend/run/confirm?set=" + url.QueryEscape(b)})
	}
	if len(vm.Sets) == 0 {
		vm.BenchNote = "找不到 " + filepath.Join(uiBenchSetDir, "*.jsonl") + "（界面要在仓库根目录起，或先 go build 出评测集）"
	}
	vm.BenchKind, vm.BenchNote = s.benchJobState(vm.BenchNote)

	lines, note := readTrendLines(vm.HistoryPath, trendTailMax)
	vm.HistoryNote = note
	vm.Sparks = buildSparks(lines)
	for i := len(lines) - 1; i >= 0; i-- { // 新的在前：趋势表是"最近发生了什么"
		l := lines[i]
		vm.History = append(vm.History, uiTrendDay{
			At: l.At, Set: l.Set, Tier: l.Tier, Score: l.Score, N: l.N, MRR: l.MRR,
			R8: l.R8, R8Set: l.R8Set, Sessions: l.Sessions,
		})
	}
	return vm, nil
}

// uiBenchSets 白名单：当前工作目录下 bench/golden/*.jsonl 的文件名（不含路径）。
//
// 为什么不接受界面传路径：命令行允许任意 --set 是能力，浏览器允许任意路径是入口
// （路径注入、拿界面跑不属于评测的文件）。表单只提交 basename，服务端按白名单拼回绝对路径。
func uiBenchSets() []string {
	matches, err := filepath.Glob(filepath.Join(uiBenchSetDir, "*.jsonl"))
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, filepath.Base(m))
	}
	sort.Strings(out)
	return out
}

// resolveBenchSet 把表单里的 basename 还原成绝对路径；不在白名单里就返回空。
func resolveBenchSet(base string) string {
	base = filepath.Base(strings.TrimSpace(base))
	for _, b := range uiBenchSets() {
		if b == base {
			abs, err := filepath.Abs(filepath.Join(uiBenchSetDir, b))
			if err != nil {
				return ""
			}
			return abs
		}
	}
	return ""
}

// trimJSONL 去掉 .jsonl 后缀（页面/回执里用好认）。
func trimJSONL(s string) string { return strings.TrimSuffix(s, ".jsonl") }

// benchJobState 上次/正在跑的评测状态。
//
// 判据只有两条，都不依赖子进程自己汇报（它可能崩在写结果之前）：
//  1. bench_results 里出现了比"开始时间"更新的成绩 → 跑完了；
//  2. 超过 uiBenchStuckAfter 还没有新成绩 → 失败/卡住（要人去终端复现）。
func (s *uiServer) benchJobState(note string) (string, string) {
	job := loadBenchJob(s.db)
	if job.At == 0 {
		return "", note
	}
	now := time.Now().UnixMilli()
	newer := false
	if res, err := s.db.LatestBenchResults(); err == nil {
		for _, r := range res {
			if r.Set == job.Set && r.CreatedAt > job.At {
				newer = true
				break
			}
		}
	}
	name := trimJSONL(filepath.Base(job.Set))
	var kind, msg string
	switch {
	case newer:
		kind = "done"
		msg = name + "：刚跑完（" + agoText(job.At) + "开始，成绩已落库）"
	case now-job.At > uiBenchStuckAfter.Milliseconds():
		kind = "stuck"
		msg = name + "：" + agoText(job.At) + "开始，到现在没有新成绩 —— 疑似失败或卡住（终端跑一遍看报错）"
	default:
		kind = "running"
		elapsed := time.Duration(now-job.At) * time.Millisecond
		msg = name + "：正在跑（已 " + elapsed.Round(time.Second).String() + "，单集通常 20–40 秒）"
	}
	if note != "" {
		msg += "；" + note
	}
	return kind, msg
}

// benchRunConfirmVM 「跑一次 bench」的确认页。
//
// 确认页必须写清三件事：跑哪一套、用哪个档位（**继承界面进程的环境**：
// `mnemo ui --tier base` 起的就跑 base，成绩也记 base）、大概多久。前两条谁都不看会踩。
func (s *uiServer) benchRunConfirmVM(base string) (uiConfirm, error) {
	abs := resolveBenchSet(base)
	if abs == "" {
		return uiConfirm{}, errUINotFound
	}
	t := tier.Resolve(s.db.Tier())
	from := "库 meta.tier"
	if v := strings.TrimSpace(os.Getenv("MNEMO_TIER")); v != "" {
		from = "界面进程的 MNEMO_TIER=" + v
	}
	vm := uiConfirm{
		Action:  "bench",
		Heading: "跑一次评测：" + trimJSONL(filepath.Base(abs)) + "？",
		Detail: "后台跑 `mnemo bench auto --set " + filepath.Base(abs) + "`：先冻结一份快照，" +
			"在快照上评测，成绩再搬回本机库（只影响这台机器的评测记录，不改语料，也不在活库上量）。",
		Effect: "档位跟着界面进程走：" + string(t) + "（" + from + "）—— 现在起的就是这一档写的成绩。" +
			"单集通常 20–40 秒；跑起来后这一页只会显示状态，不等结果。",
		PostTo: "/trend/run",
		Back:   "/trend",
		CSRF:   s.token,
	}
	if !tier.IsPro(t) {
		vm.Effect += " 想同时看 pro：另起一个 `mnemo ui --tier pro --addr 127.0.0.1:18401`。"
	}
	return vm, nil
}

// runBench 触发一次后台评测（`spawnSelf("bench","eval",…,"--save")`）。
//
// 三条闸：白名单（只收 basename）、正在跑就不再来一次、档位闸交给 bench 自己（CLI 同一条路）。
// 不返回 409 而回 303+回执码：与「立即维护」同一个交互（刷新即看到"正在跑"），
// 浏览器不该因为"还有任务在跑"看到一个错误页。
func (s *uiServer) runBench(w http.ResponseWriter, r *http.Request) error {
	base := r.PostFormValue("set")
	abs := resolveBenchSet(base)
	if abs == "" {
		return fmt.Errorf("%q 不在白名单里（可选：%s）", base, strings.Join(uiBenchSets(), ", "))
	}
	if kind, _ := s.benchJobState(""); kind == "running" {
		http.Redirect(w, r, "/trend?ok=bench-busy", http.StatusSeeOther)
		return nil
	}
	job := uiBenchJob{At: time.Now().UnixMilli(), Set: abs}
	raw, _ := json.Marshal(job)
	if err := s.withWriteDB(func(db *store.DB) error {
		return db.MetaSet(metaUIBench, string(raw))
	}); err != nil {
		return err
	}
	// 先记时间再 spawn：spawn 失败也要留下痕迹（页面上会显示"疑似失败"而不是什么都没有）
	if !spawnBenchFn("bench", "auto", "--db", s.dbPath, "--set", abs) {
		http.Redirect(w, r, "/trend?ok=bench-fail", http.StatusSeeOther)
		return nil
	}
	http.Redirect(w, r, "/trend?ok=bench-start&n="+url.QueryEscape(trimJSONL(filepath.Base(abs))), http.StatusSeeOther)
	return nil
}

// loadBenchJob 读 meta 里的评测任务记录。
func loadBenchJob(db *store.DB) uiBenchJob {
	var job uiBenchJob
	raw, err := db.MetaGet(metaUIBench)
	if err != nil || raw == "" {
		return job
	}
	_ = json.Unmarshal([]byte(raw), &job)
	return job
}

// readTrendLines 读 trend.jsonl 的尾部（最多 n 行）。
//
// 这个文件是**无界追加**的（每次 --save 一行），而且手写/半截行是常态，
// 所以：按行解析、坏行跳过并计数、只保留最后 n 行 —— 界面不能因为一行坏数据整页挂掉。
func readTrendLines(path string, n int) ([]trendLine, string) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "还没有趋势历史（" + path + "）：每跑一次 `bench eval --save` 会追加一行"
	}
	defer f.Close()
	var all []trendLine
	bad := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var l trendLine
		if err := json.Unmarshal([]byte(raw), &l); err != nil || l.At == "" || l.Set == "" {
			bad++
			continue
		}
		all = append(all, l)
	}
	if e := sc.Err(); e != nil {
		return nil, "读趋势文件失败：" + e.Error()
	}
	note := ""
	if bad > 0 {
		note = strconv.Itoa(bad) + " 行解析失败（跳过）"
	}
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all, note
}

// buildSparks 汇总每套集的 hit@1 走势（分 base/pro 两条）。
//
// 只画 hit@1（第一个数）：它是"第一个答案对不对"，也是各套集最常被引用的一列。
// 集名按字母序，保证刷新两次顺序一样（map 遍历顺序是随机的）。
func buildSparks(lines []trendLine) []uiTrendSpark {
	type series struct {
		base, pro         []float64
		baseLast, proLast string
	}
	bySet := map[string]*series{}
	for _, l := range lines {
		v, ok := hit1Of(l.Score)
		if !ok {
			continue // 不是 "a/b/c" 三元组（手改/半截行）：跳过，别把噪声画成走势
		}
		sv := bySet[l.Set]
		if sv == nil {
			sv = &series{}
			bySet[l.Set] = sv
		}
		if strings.EqualFold(l.Tier, "pro") {
			sv.pro = append(sv.pro, v)
			sv.proLast = l.Score
		} else {
			sv.base = append(sv.base, v)
			sv.baseLast = l.Score
		}
	}
	names := make([]string, 0, len(bySet))
	for n := range bySet {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]uiTrendSpark, 0, len(names))
	for _, n := range names {
		sv := bySet[n]
		points := len(sv.base)
		if len(sv.pro) > points {
			points = len(sv.pro)
		}
		out = append(out, uiTrendSpark{
			Name:      n,
			BaseSpark: sparkText(sv.base),
			ProSpark:  sparkText(sv.pro),
			BaseLast:  sv.baseLast,
			ProLast:   sv.proLast,
			BaseSpan:  spanText(sv.base),
			ProSpan:   spanText(sv.pro),
			Points:    points,
		})
	}
	return out
}

// spanText 一串数值的跨度（"651–655"）；少于两个点就用最后一个值本身。
func spanText(vals []float64) string {
	if len(vals) == 0 {
		return ""
	}
	lo, hi := vals[0], vals[0]
	for _, v := range vals[1:] {
		if v < lo {
			lo = v
		}
		if v > hi {
			hi = v
		}
	}
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	if lo == hi {
		return f(lo)
	}
	return f(lo) + "–" + f(hi)
}

// hit1Of 取 "655/660/660" 的第一个数（hit@1）。不是这种三元组就返回 false。
func hit1Of(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "/") {
		return 0, false
	}
	head, _, ok := strings.Cut(s, "/")
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(head), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// sparkBlocks 火花线用的 8 个字符（由低到高）。
var sparkBlocks = []rune("▁▂▃▄▅▆▇█")

// sparkText 把一串数值画成 ▁▂▃▄▅▆▇█。
//
// 为什么不用图表库：本仓约束是单二进制 + 不引第三方前端依赖（方案 §五），
// 而"hit@1 是不是在往下走"这件事，一行字符就能看出来，不值得为它引一整个图表库。
// 退化情况：0 个数 → 空串；全相等 → 一律 ▅（显示"平"，而不是假造波动）。
func sparkText(vals []float64) string {
	if len(vals) == 0 {
		return ""
	}
	lo, hi := vals[0], vals[0]
	for _, v := range vals[1:] {
		if v < lo {
			lo = v
		}
		if v > hi {
			hi = v
		}
	}
	var b strings.Builder
	if hi == lo {
		for range vals {
			b.WriteRune(sparkBlocks[len(sparkBlocks)/2])
		}
		return b.String()
	}
	for _, v := range vals {
		idx := int((v - lo) / (hi - lo) * float64(len(sparkBlocks)-1))
		if idx < 0 {
			idx = 0
		}
		if idx >= len(sparkBlocks) {
			idx = len(sparkBlocks) - 1
		}
		b.WriteRune(sparkBlocks[idx])
	}
	return b.String()
}
