package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// 反馈日志（feedback.jsonl）：召回/注入的记账，先追加到文件、再由维护批量落库。
//
// 为什么要这一层（而不是直接写 query_log）：inject 每轮都跑，而它现在是**只读**打开
// （不抢写锁、不跑迁移）。为了记一行审计数据去开写连接，既违背只读的初衷，也会让
// 每轮注入多付一次锁竞争。追加一行到文件是 O_APPEND（微秒级、无锁），落库交给
// 后台的 maintain —— 这是"零常驻"约束下唯一自洽的形状。
//
// 语义：query_log 记"召回要了什么、给了什么"，inject_log 记"真的注入给模型了什么"。
// 两者是后续权重微调 / 零命中分析 / 每周回放的原料。

// EchoSuppressOn 回声抑制开关（P2，默认开；`MNEMO_ECHO=0/off/false/no` 关）。
//
// 放在 store 而不是 retrieve：两个入口（inject / recall 调用链）共用同一份判定，
// 而且 retrieve 的旋钮注册表测试只扫 retrieve 包，这个键由文档覆盖。
func EchoSuppressOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MNEMO_ECHO"))) {
	case "0", "off", "false", "no":
		return false
	}
	return true
}

// FeedbackEnabled 反馈记账是否开启（`MNEMO_FEEDBACK=0` 关，默认开）。
//
// 放在 store 而不是 cmd：主动查询的账有两个入口（CLI recall / MCP），不属于同一个包，
// 而判定必须一致 —— 否则评测脚本只关掉一半的记账。
func FeedbackEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MNEMO_FEEDBACK"))) {
	case "0", "off", "false":
		return false
	}
	return true
}

// LogActive 主动查询的记账：**追加 feedback.jsonl**，不写库。
//
// 为什么不直接写 query_log（2026-12-01 查出来的两个洞）：
//  1. inject 与 MCP 服务都用**只读连接**（`LogQuery` 在只读上退化为空操作），
//     所以 MCP 的召回从来没进过任何统计；
//  2. CLI `recall` 不带 `--mode` 时走 `Recall`，不经过带记账的 `SearchWith` ——
//     而它正是 `memory_search` 工具（本机 84 次真实调用）走的那条路。
//
// 后果是"主动查询≈0 次"这个结论其实是**测量缺口**，不是使用缺口（见
// `mnemo-实测记录/bench-tuning.md` §133）。JSONL 无锁、只读库也能写，再由
// maintain / `feedback --drain` 批量落 query_log（mode=recall）。
// entrance：cli / mcp / hook / skill（见 NormalizeEntry）。空串按 cli 记。
func LogActive(dbPath, mode, q, project, entrance string, resultN, bytes, latencyMS int, sids []string) {
	if dbPath == "" || !FeedbackEnabled() {
		return
	}
	if len(sids) > 5 {
		sids = sids[:5]
	}
	_ = AppendFeedback(FeedbackPath(dbPath), FeedbackRow{
		Kind: "recall", Mode: mode, Q: q, Project: project, Entrance: NormalizeEntry(entrance),
		ResultN: resultN, Bytes: bytes, LatencyMS: latencyMS, Sids: sids,
	})
}

// FeedbackRow 一条反馈记录（JSONL 一行）。
type FeedbackRow struct {
	TS        int64    `json:"ts"`
	Kind      string   `json:"kind"` // inject | recall
	Mode      string   `json:"mode,omitempty"`
	Q         string   `json:"q"`
	Project   string   `json:"project,omitempty"`
	ResultN   int      `json:"result_n"`
	Bytes     int      `json:"bytes"`
	LatencyMS int      `json:"latency_ms"`
	Sids      []string `json:"sids,omitempty"` // 命中的会话（前几条，够做近因分析）
	Hook      string   `json:"hook,omitempty"` // inject 专用：session_start 等
	// Session 当前 harness 会话 id（pi/Claude 传进来的），与索引里的会话 id 同源。
	// 它是"注入采纳率"的钥匙：没有它就无法把注入与"后来发生了什么"对上（见 adopt.go）。
	Session string `json:"session,omitempty"`
	// Keys 注入文本里的判别片段（见 InjectKeys）。存这里而不是存全文：一行 ≤6 段 ×40 字，
	// 落库后能直接做子串匹配，且不把上下文原文再复制一份。
	Keys []string `json:"keys,omitempty"`
	// Entrance 这条记录从哪儿进来（v21）：cli / mcp / hook / skill。
	Entrance string `json:"entrance,omitempty"`
	// Skip 探针输入预过滤的原因码（v24，非空时 Mode = ModeInjectSkip）：这条输入**没发召回查询**。
	Skip string `json:"skip,omitempty"`
	// NearMiss 被 minScore/预算裁剪的近失候选（v27，脱敏：只带 sid+score，cap 5 条/轮）。
	NearMiss []NearMiss `json:"near_miss,omitempty"`
	// EchoBlocked 回声抑制挡下的候选条数（v27，只记数量不记原文，供影子对账）。
	EchoBlocked int `json:"echo_blocked,omitempty"`
}

// NearMiss 一条被 minScore/预算裁剪的近失候选（只带 sid+score，不带标题/正文）。
type NearMiss struct {
	SID   string  `json:"sid"`
	Score float64 `json:"score"`
}

// TailHintPrefix 注入块末尾的深读指引行前缀（P3，不是注入内容，InjectKeys 要跳过它）。
const TailHintPrefix = "深读:"

// NoteUsageWindowDays per-note 使用表的滚动窗口（天）。
const NoteUsageWindowDays = 30

// ShadowThresholdLine shadow 达标线（ranker 重训启用条件）。
const ShadowThresholdLine = "shadow 达标线（ranker 重训启用条件）：会话归属覆盖率 ≥80% · 采纳判定抽查误判 ≤2/20 · 采纳 note ≥30 条且 zero-open ≥5 条 · shadow ≥2 周"

// ModeInjectSkip 是 query_log.mode 的一个取值：探针递进来的输入被预过滤拦下，只留痕不发查询。
//
// 为什么不复用 mode='inject' + result_n=0：那样 `feedback` 的注入次数、空注入率、
// `adopt` 的注入总数全被假注入污染（根本没有召回发生过）。单独一个 mode 值，
// 既让上面那些统计一句 SQL 就绕开，又能逐条回放对账。
const ModeInjectSkip = "inject_skip"

// FeedbackPath 反馈日志路径（与库同目录，便于"整个数据目录备份/搬家"）。
func FeedbackPath(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "feedback.jsonl")
}

// AppendFeedback 追加一条（不建库、不加锁、失败不影响主链路）。
func AppendFeedback(path string, row FeedbackRow) error {
	if row.TS == 0 {
		row.TS = NowMS()
	}
	b, err := json.Marshal(row)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b = append(b, '\n')
	_, err = f.Write(b)
	return err
}

// DrainFeedback 把反馈日志导入 query_log / inject_log，返回导入条数。
//
// 用 rename 而不是"读完再截断"：rename 是原子的，读完之后新追加的行会落在新文件里，
// 不会在"读"和"截断"之间丢掉（这类丢数据在靠日志做闭环时是致命的）。
func (d *DB) DrainFeedback(path string) (int, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	draining := path + ".draining"
	if err := os.Rename(path, draining); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// 没有新反馈（最常见的空转路径）：不无条件全量重算 note_usage。
			// 那张表是 30 天**滚动**窗口的派生表，永不重算会让过期行留在表里（跨窗口失真）；
			// 但每次空转都重算又是纯浪费（粒度内结果一模一样）。
			// 所以只在距上次重建超过 NoteUsageRebuildEveryMS（1 天）时才重算一次。
			// 空转路径的 rebuild 失败同样不上抛（与下方真实 drain 路径同一口径）：
			// 没有数据落库，却让 CLI 非零退出且不打印「已落库 0 条」会误导。
			_ = d.maybeRebuildNoteUsage(NowMS())
			return 0, nil
		}
		return 0, err
	}
	f, err := os.Open(draining)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	tx, err := d.w.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 4<<20)
	n := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row FeedbackRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			continue // 半截行（进程被杀）直接跳，不让一条坏行堵住整批
		}
		mode := row.Mode
		if mode == "" {
			mode = row.Kind
		}
		if _, err := tx.Exec(`INSERT INTO query_log(ts, mode, q, project, result_n, bytes, latency_ms, picked_ids, entrance, skip_reason, near_miss, echo_blocked)
			VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12)`, row.TS, mode, row.Q, nullIfEmpty(row.Project),
			row.ResultN, row.Bytes, row.LatencyMS, nullIfEmpty(strings.Join(row.Sids, ",")),
			NormalizeEntry(row.Entrance), row.Skip, marshalNearMiss(row.NearMiss), row.EchoBlocked); err != nil {
			return 0, err
		}
		// inject_log 只记**真的发生过注入**的行：ModeInjectSkip 是"没发查询"的留痕，
		// 它进了 inject_log 就会冒充注入次数（`feedback adopt` 的注入总数、采纳率分母全脏）。
		if row.Kind == "inject" && mode != ModeInjectSkip {
			hook := NormalizeHook(row.Hook)
			// items_json 新格式 {sids,keys}；老行仍是纯数组，读侧两种都认（adopt.go: adoptItems）。
			items, _ := json.Marshal(map[string]any{"sids": row.Sids, "keys": row.Keys})
			var sid any
			if row.Session != "" {
				sid = row.Session
			}
			if _, err := tx.Exec(`INSERT INTO inject_log(session_id, ts, hook, bytes, items_json)
				VALUES(?1, ?2, ?3, ?4, ?5)`, sid, row.TS, hook, row.Bytes, string(items)); err != nil {
				return 0, err
			}
		}
		n++
	}
	if err := sc.Err(); err != nil {
		return n, err
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	if err := os.Remove(draining); err != nil {
		return n, err
	}
	// 到这里 query_log/inject_log 已提交、.draining 也已删：数据确实已落库。
	// rebuildNoteUsage 失败不能当 drain 失败上抛（否则 CLI 以错误退出且不打印「已落库 N 条」、
	// maintain 报「反馈落库失败」——与事实相反）。note_usage 是幂等派生表，
	// 下次真实 drain / maintain 会自动重试。
	_ = d.rebuildNoteUsage(NowMS())
	return n, nil
}

// NoteUsageRebuildEveryMS note_usage 空转重算的最小间隔（窗口粒度：1 天）。
const NoteUsageRebuildEveryMS = 24 * 3600 * 1000

// noteUsageRebuiltMeta 记录上次重建 note_usage 的时刻（meta 表，不建新表）。
const noteUsageRebuiltMeta = "note_usage_rebuilt_at"

// maybeRebuildNoteUsage 空转（没新反馈）时的 note_usage 保鲜：
// 只在距上次重建 ≥ NoteUsageRebuildEveryMS 时重算一次（30 天滚动窗口靠它跟上时间）。
func (d *DB) maybeRebuildNoteUsage(nowMS int64) error {
	if d.w == nil {
		return nil
	}
	last := int64(0)
	if s, err := d.MetaGet(noteUsageRebuiltMeta); err == nil {
		if v, perr := strconv.ParseInt(strings.TrimSpace(s), 10, 64); perr == nil {
			last = v
		}
	}
	if last > 0 && nowMS-last < NoteUsageRebuildEveryMS {
		return nil
	}
	return d.rebuildNoteUsage(nowMS)
}

// marshalNearMiss 把近失候选序列化成 query_log.near_miss 的 JSON（空切片存空串）。
func marshalNearMiss(ns []NearMiss) string {
	if len(ns) == 0 {
		return ""
	}
	b, err := json.Marshal(ns)
	if err != nil {
		return ""
	}
	return string(b)
}

// NoteUsageRow per-note 使用统计（近 30 天）。
type NoteUsageRow struct {
	NoteID        int64 `json:"note_id"`
	Injected      int   `json:"injected"`
	Adopted       int   `json:"adopted"`
	LastAdoptedAt int64 `json:"last_adopted_at"`
}

// noteIDFromSID 从 `note:<id>` 伪会话 id 取笔记 id。
func noteIDFromSID(sid string) (int64, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(sid), "note:")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// rebuildNoteUsage 重算 per-note 近 30 天使用表（注入次数 / 采纳次数 / 最后采纳时间）。
//
// 注入次数从 inject_log.items_json 里的 note:<id> 数；采纳判定复用 adoptEval（与
// `mnemo feedback adopt` 同一条漏斗，不写第二份）。在 maintain / feedback drain 落完库后调用。
func (d *DB) rebuildNoteUsage(nowMS int64) error {
	if d.w == nil {
		return nil
	}
	since := nowMS - int64(NoteUsageWindowDays)*24*3600*1000
	type usage struct{ injected, adopted, last int64 }
	m := map[int64]*usage{}
	get := func(id int64) *usage {
		if m[id] == nil {
			m[id] = &usage{}
		}
		return m[id]
	}
	rows, err := d.R().Query(`SELECT COALESCE(items_json,'') FROM inject_log WHERE ts >= ?1`, since)
	if err != nil {
		return err
	}
	for rows.Next() {
		var items string
		if err := rows.Scan(&items); err != nil {
			rows.Close()
			return err
		}
		sids, _ := adoptItems(items)
		for _, sid := range sids {
			if id, ok := noteIDFromSID(sid); ok {
				get(id).injected++
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	_, adRows, err := d.adoptEval(since, nowMS, "", true)
	if err != nil {
		return err
	}
	for _, r := range adRows {
		if !r.Adopted {
			continue
		}
		for _, sid := range r.Sids {
			if id, ok := noteIDFromSID(sid); ok {
				u := get(id)
				u.adopted++
				if r.TS > u.last {
					u.last = r.TS
				}
			}
		}
	}
	tx, err := d.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM note_usage`); err != nil {
		return err
	}
	for id, u := range m {
		if _, err := tx.Exec(`INSERT INTO note_usage(note_id, injected_30d, adopted_30d, last_adopted_at, updated_at)
			VALUES(?1,?2,?3,?4,?5)`, id, u.injected, u.adopted, u.last, nowMS); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// 记下重建时刻：空转路径（DrainFeedback 的 ErrNotExist 分支）据此决定要不要重算
	// （见 maybeRebuildNoteUsage）；写 meta 失败不影响表内容，忽略。
	_ = d.MetaSet(noteUsageRebuiltMeta, strconv.FormatInt(nowMS, 10))
	return nil
}

// NoteUsageRows 读 per-note 使用表（注入多的在前）。
func (d *DB) NoteUsageRows() ([]NoteUsageRow, error) {
	rows, err := d.R().Query(`SELECT note_id, injected_30d, adopted_30d, last_adopted_at FROM note_usage
		ORDER BY injected_30d DESC, note_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NoteUsageRow
	for rows.Next() {
		var r NoteUsageRow
		if err := rows.Scan(&r.NoteID, &r.Injected, &r.Adopted, &r.LastAdoptedAt); err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ZeroOpenNotes 返回 zero-open 清单：近 30 天注入 >= minInject 且采纳=0 的 note id 列表。
func (d *DB) ZeroOpenNotes(minInject int) ([]int64, error) {
	if minInject <= 0 {
		minInject = 5
	}
	rows, err := d.R().Query(`SELECT note_id FROM note_usage
		WHERE injected_30d >= ?1 AND adopted_30d = 0 ORDER BY note_id`, minInject)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// NearMissBucket near-miss 直方图的一个桶。
type NearMissBucket struct {
	Range string `json:"range"`
	Count int    `json:"count"`
}

// NearMissReport near-miss 直方图与调参建议。
type NearMissReport struct {
	Total        int              `json:"total"`
	IgnoredNoise int              `json:"ignored_noise"`
	Buckets      []NearMissBucket `json:"buckets"`
	Suggestion   string           `json:"suggestion"`
}

// NearMissReportOf 读窗口内的 near-miss 记录，出直方图与建议行。
//
// 分桶下界从 0.016 起（避开随机串最近邻噪声带 0.013~0.016）；建议行只在真命中量级
// （0.05+）与噪声带可分时才建议动阈值，否则维持 minScore 不变。
func (d *DB) NearMissReportOf(sinceMS int64) (NearMissReport, error) {
	rep := NearMissReport{Buckets: []NearMissBucket{
		{Range: "[0.016,0.02)"}, {Range: "[0.02,0.03)"}, {Range: "[0.03,0.05)"},
		{Range: "[0.05,0.08)"}, {Range: "[0.08,+∞)"},
	}}
	rows, err := d.R().Query(`SELECT COALESCE(near_miss,'') FROM query_log
		WHERE ts >= ?1 AND near_miss <> ''`, sinceMS)
	if err != nil {
		return rep, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return rep, err
		}
		var ns []NearMiss
		if json.Unmarshal([]byte(raw), &ns) != nil {
			continue
		}
		for _, n := range ns {
			rep.Total++
			s := n.Score
			switch {
			case s < 0.016:
				rep.IgnoredNoise++
			case s < 0.02:
				rep.Buckets[0].Count++
			case s < 0.03:
				rep.Buckets[1].Count++
			case s < 0.05:
				rep.Buckets[2].Count++
			case s < 0.08:
				rep.Buckets[3].Count++
			default:
				rep.Buckets[4].Count++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return rep, err
	}
	high05 := rep.Buckets[3].Count + rep.Buckets[4].Count
	mid03 := rep.Buckets[2].Count + high05
	switch {
	case high05 > 0:
		rep.Suggestion = fmt.Sprintf("建议：有 %d 条近失落在真命中量级（≥0.05，与噪声带 0.013~0.016 可分）——先抽 10 条人工看，再决定是否降 minScore 或放宽预算", high05)
	case mid03 >= 3:
		rep.Suggestion = fmt.Sprintf("建议：有 %d 条近失 ≥0.03（避开噪声带），可先 A/B 试 --min-score 0.03（shadow 对拍 hit 不降再切）", mid03)
	case rep.Total-rep.IgnoredNoise > 0:
		rep.Suggestion = "建议：近失集中在阈值下方且与噪声带（0.013~0.016）不可分，维持当前 minScore 不变"
	default:
		rep.Suggestion = "建议：窗口内没有可分的高分近失，维持当前 minScore 不变"
	}
	return rep, nil
}

// FeedbackStat 一个查询的聚合（反馈摘要用）。
type FeedbackStat struct {
	Q        string `json:"q"`
	Times    int    `json:"times"`
	ZeroHits int    `json:"zero_hits"`
	LastTS   int64  `json:"last_ts"`
	Shape    string `json:"shape,omitempty"` // query | prompt
}

// 查询形状：把“人真问的一句话”与“harness 灌进来的整段提示”分开。
//
// 为什么必须有（2026-12-06 实测）：`feedback gaps --days 14 --top 40` 里 5 条是
// 2044 / 1421 / 472 字的指令体或 JSON（wf review 把整段任务提示当查询），它们永远零命中，
// 却被算进“该换说法”。`query_log` 没有 caller 列，所以按形状在**读时**分 ——
// 对历史数据同样生效，也不用改 schema。
const (
	ShapeQuery  = "query"  // 人问的一句
	ShapePrompt = "prompt" // 机器灌进来的指令体
)

// PromptRuneLimit 超过这个字数就是指令体（人真问的话极少超一句）。
const PromptRuneLimit = 160

// promptPrefixes 是“开头就是机器输”的样板头（harness / 子代理模板 / 序列化载荷）。
//
// 两个读侧/写侧分类器共用这一张表（2026-12-17 合并）：以前 QueryShape 里有份硬编码，
// 探针预过滤又得再拄一份 —— 两份迟早分叉（一处加了 `<idl:` 另一处没加，统计与过滤就对不上账）。
var promptPrefixes = []string{"Task:", "task:", "你是", "请在", "请把", "请按", "##", "[", "{", "<"}

// QueryShape 按形状分类一条查询（零模型、可解释）。
func QueryShape(q string) string {
	s := strings.TrimSpace(q)
	if utf8.RuneCountInString(s) > PromptRuneLimit || strings.ContainsAny(s, "\n\r") {
		return ShapePrompt
	}
	for _, p := range promptPrefixes {
		if strings.HasPrefix(s, p) {
			return ShapePrompt
		}
	}
	return ShapeQuery
}

// ---- 探针输入预过滤（写侧，v24）----

// 预过滤的原因码。每个码都对应一类“不是人在说话”的输入，全部可回放对账
// （`mnemo inject --filter-file <sqlite3 -json 导出的样本>`）。
const (
	SkipPunctOnly    = "punct_only"    // 整串没有任何字母/数字/CJK：'}'、'{'、'[]'、'```'
	SkipCodeDump     = "code_dump"     // 代码/脚本粘贴：``` 围栏开头，或多行且几乎无自然语言
	SkipCommandLine  = "command_line"  // shell 命令行：首 token 是已知命令且整串没有自然语言残留
	SkipTaskTemplate = "task_template" // 子代理/harness 模板头：'Task: …'、'你是…'、'## …'
	SkipPathRef      = "path_ref"      // 路径:行号引用（整串都是 file:line / 标识符）
	SkipPayload      = "payload"       // JSON / XML 载荷：以 { [ 开头，或以 <tag> 开头
)

// 代码/命令里才有的 token 形状（含路径、flag、重定向、括号）。自然语言几乎不会整串命中它。
var refTokenRe = regexp.MustCompile(`^[A-Za-z0-9_./:@#()\[\]{}"',=+*~^&%$!?;\\|<>-]+$`)

// pathRefRe 首个 token 是 `a/b/c.go:` / `a/b/c.go:45` / `a/b/c.md:` 这种引用。
var pathRefRe = regexp.MustCompile(`^[\w.\-/]+\.\w{1,8}(:\d*)?\s*$`)

// tagOpenRe 开头的标签：`<system>`、`</response>`、`<idl:tool_execute …>`。
var tagOpenRe = regexp.MustCompile(`^</?[A-Za-z_!][\w:.-]*[^>]*>`)

// shellCommands 会被当作“这是一条命令而不是一个问题”的首 token。
//
// 只收开发机工具名，故意做得窄：靠“像不像命令”判机器输入比靠“长度”判安全 ——
// 误判一条真问题是“注入变成哑巴”，漏判一条命令只是多一行零命中。
var shellCommands = map[string]bool{
	"git": true, "cd": true, "ls": true, "cat": true, "grep": true, "rg": true, "find": true,
	"echo": true, "go": true, "make": true, "sed": true, "awk": true, "jq": true, "curl": true,
	"python": true, "python3": true, "pip": true, "pytest": true, "bash": true, "sh": true, "zsh": true,
	"sqlite3": true, "node": true, "npm": true, "npx": true, "pnpm": true, "yarn": true,
	"mnemo": true, "./mnemo": true, "./bin/mnemo": true, "bin/mnemo": true, "docker": true,
	"kubectl": true, "helm": true, "ssh": true, "scp": true, "rsync": true, "tar": true,
	"mkdir": true, "rm": true, "cp": true, "mv": true, "touch": true, "printf": true, "export": true,
	"source": true, "head": true, "tail": true, "diff": true, "wc": true, "sort": true, "xargs": true,
	"brew": true, "gh": true, "uv": true, "tsc": true, "staticcheck": true, "gofmt": true,
}

// ProbeSkipReason 回答“这条输入要不要发召回查询”：返回非空 = 不发，并带上原因码。
//
// 为什么需要（任务卡 20261217-0056 阶段 1）：harness 每轮的探针输入里有相当一块根本不是人在
// 说话 —— 工具调用的收尾括号（'}' 在近 14 天零命中里出现 94 次）、粘贴的 git 命令、
// 子代理模板头（'Task: 审查范围是 …'）、`file.go: sym:123,` 这种代码引用。它们结构上打不出
// 词法命中，却每条都在 query_log 留一行 result_n=0，“per_turn 零命中 84%”这个数因此不可信。
//
// 判据只有一条：**输入没有自然语言特征**。刻意不碰“短确认词”（'好的'、'继续3d-3g'）：
// 那是人说的话，滤它等于把注入变成哑巴；而“要不要收缩 per_turn”应该由复量窗口用干净数据拍。
//
// 纯函数：无库、无环境变量、无副作用（表驱动单测直接钉四类真实样例）。
func ProbeSkipReason(q string) string {
	s := strings.TrimSpace(q)
	if s == "" {
		return SkipPunctOnly
	}
	// ① 纯标点/符号（没有任何字母、数字、CJK 字符）：'}'、'{'、'[]'、'```'
	if !hasWordRune(s) {
		return SkipPunctOnly
	}
	// ② 子代理/harness 模板头
	if hasAnyPrefix(s, []string{"Task:", "task:", "你是", "请在", "请把", "请按"}) || strings.HasPrefix(s, "## ") {
		return SkipTaskTemplate
	}
	// ②b workflow 模板句（P3）：agents 收尾的固定句式（「严格只输出一个 ```json」/「改动：… gate：… 待确认：… 下一轮：…」）。
	// 这些是 agent 自己的报告骨架，不是人问的话 —— 它们永远零命中，却占 feedback gaps top3 的名额。
	if isWorkflowTemplate(s) {
		return SkipTaskTemplate
	}
	// ③ 序列化载荷：JSON 开头（人或模型真提问不会以 `{` / `["` 开头）或标签开头
	if s[0] == '{' {
		return SkipPayload
	}
	if s[0] == '[' && len(s) > 1 && strings.ContainsAny(string(s[1]), `{"'0123456789`) {
		return SkipPayload
	}
	if tagOpenRe.MatchString(s) {
		return SkipPayload
	}
	// ③b 审查/工具回显的结构化 finding 数组（`… 候选：[{"file":…}]`）：机器产出的表，不是提问
	if strings.Contains(s, `[{"`) && cjkRatio(s) < 0.15 {
		return SkipPayload
	}
	// ④ 代码粘贴：``` 围栏开头，或多行且几乎没中文/没句子标点
	if strings.HasPrefix(s, "```") {
		return SkipCodeDump
	}
	toks := strings.Fields(s)
	// ⑤ shell 命令行：首 token 是已知命令，且整串没 CJK、每个 token 都像命令参数
	if len(toks) > 1 && shellCommands[toks[0]] && !hasCJK(s) && allRefTokens(toks) {
		return SkipCommandLine
	}
	// ⑤b `git diff <sha>..<sha> -- <paths>` 取数指令（也覆盖 `取改动用：git diff …` 这种带标签头的
	// 变体）：中文占比极低 = 标签只是前缀，主体是命令。
	if strings.Contains(s, "git diff ") && !hasQuestionMark(s) && cjkRatio(s) < 0.12 {
		return SkipCommandLine
	}
	// ⑥ 路径:行号引用：`cmd/mnemo/ui_view.go: pageRevsVM:1109,`（也包括清单条目
	// `- cmd/…: 1109,` / `15: cmd/…`：开头的项目符不是自然语言）
	if first := firstContentToken(toks); first != "" && pathRefRe.MatchString(first) && !hasCJK(s) && allRefTokens(toks) {
		return SkipPathRef
	}
	// ⑦ 多行代码块（没围栏）：≥3 行 且 CJK 占比 <5% 且 多数行带代码形状
	if strings.Count(s, "\n") >= 2 && !hasSentenceMark(s) {
		if cjkRatio(s) < 0.05 && codeLineRatio(s) >= 0.6 {
			return SkipCodeDump
		}
	}
	return ""
}

// isWorkflowTemplate workflow/agent 固定的报告模板句（P3：feedback gaps top3 的模板句类目）。
//
// 判据刻意窄：**整句就是模板骨架**（「严格只输出…json」「改动：…gate：…待确认：…下一轮：…」），
// 不是"含这些词的人话"—— 人真问"下一轮改什么"不能被拦（那条是正常提问）。
// 裸前缀「只输出」不算模板（2027-01-01 拍板 C）：真人以「只输出 json 怎么配？」开头提问
// 会被误拦 —— 只保留「严格只输出 / 请只输出」两个模板前缀。
func isWorkflowTemplate(s string) bool {
	// 「严格只输出一个 ```json …」/「请只输出 JSON，不要解释」
	// 问句（带？/?）不算模板：真人也会以「请只输出 JSON 怎么配？」开头提问（2027-01-01 债务）。
	if (strings.HasPrefix(s, "严格只输出") || strings.HasPrefix(s, "请只输出")) && !strings.ContainsAny(s, "？?") {
		low := strings.ToLower(s)
		if strings.Contains(low, "json") || strings.Contains(s, "```") {
			return true
		}
	}
	// agents 的四段收尾骨架：改动 / gate / 待确认 / 下一轮（至少命中三段才算整句模板）。
	segs := 0
	for _, k := range []string{"改动：", "gate：", "待确认：", "下一轮："} {
		if strings.Contains(s, k) {
			segs++
		}
	}
	return segs >= 3
}

// hasWordRune 串里有没有字母/数字/CJK（全是标点与空白就返回 false）。
func hasWordRune(s string) bool {
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			return true
		case r >= 0x4e00 && r <= 0x9fff, r >= 0x3040 && r <= 0x30ff:
			return true
		}
	}
	return false
}

func hasCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4e00 && r <= 0x9fff {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// markerOnly 这个 token 只是项目符（`-`、`*`、`15:`、`2)`），没有内容。
func markerOnly(tok string) bool {
	if tok == "" {
		return true
	}
	for _, r := range tok {
		switch {
		case r == '-' || r == '*' || r == '>' || r == '.' || r == ')' || r == ':' ||
			r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// firstContentToken 第一个不是项目符的 token（让路径引用规则能吃 `- cmd/x.go: 12,` 这种清单行）。
func firstContentToken(toks []string) string {
	for _, t := range toks {
		if !markerOnly(t) {
			return t
		}
	}
	return ""
}

func allRefTokens(toks []string) bool {
	for _, t := range toks {
		if !refTokenRe.MatchString(t) {
			return false
		}
	}
	return true
}

// hasSentenceMark 有句子级标点（问/句/逗/顿）就意味着人在说话，不按代码处理。
//
// 刻意**不含** `:;()` 与 `!` —— 代码与命令里到处是它们（shebang 就带 `!`），
// 放进判据会让多行代码块永远滤不掉。
func hasSentenceMark(s string) bool {
	return strings.ContainsAny(s, "?？。，、")
}

// hasQuestionMark 只看问号与「怎么/为什么/如何」类词：人让工具干什么会说「git diff 怎么用」，
// 而机器递进来的取数指令不会。
func hasQuestionMark(s string) bool {
	return strings.ContainsAny(s, "?？")
}

func cjkRatio(s string) float64 {
	total, c := 0, 0
	for _, r := range s {
		if r <= ' ' {
			continue
		}
		total++
		if r >= 0x4e00 && r <= 0x9fff {
			c++
		}
	}
	if total == 0 {
		return 0
	}
	return float64(c) / float64(total)
}

// codeWords 只在这些控制字/命令字开头时才算代码行（人写的英文段落不会以 `then` 起头）。
var codeWords = map[string]bool{
	"if": true, "then": true, "fi": true, "else": true, "elif": true, "for": true, "while": true,
	"do": true, "done": true, "esac": true, "case": true, "set": true, "export": true, "local": true,
	"echo": true, "cd": true, "source": true, "return": true, "def": true, "import": true,
	"func": true, "function": true, "class": true, "from": true, "const": true, "let": true,
	"var": true, "sudo": true, "apt": true, "brew": true, "npm": true, "pip": true, "uv": true,
	"curl": true, "wget": true, "python": true, "python3": true, "node": true, "go": true,
	"git": true, "make": true, "awk": true, "sed": true, "jq": true, "true": true, "false": true,
}

// codeLineRatio 多行文本里“这一行像代码”的占比：带括号/分号/管道，或以控制字、命令字起头。
func codeLineRatio(s string) float64 {
	lines := strings.Split(s, "\n")
	tot, code := 0, 0
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		tot++
		w := l
		if i := strings.IndexAny(w, " \t"); i > 0 {
			w = w[:i]
		}
		if strings.ContainsAny(l, "{}[]();|<>") || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "!") ||
			strings.HasPrefix(l, "-") || strings.HasPrefix(l, "\"") || strings.HasPrefix(l, "$") ||
			strings.Contains(l, "=>") || codeWords[strings.ToLower(strings.Trim(w, ";"))] {
			code++
		}
	}
	if tot == 0 {
		return 0
	}
	return float64(code) / float64(tot)
}

// FeedbackSummary 反馈摘要：近 since 毫秒内注入/召回的分布与最该看的几条。
//
// "最该看"的两个信号（都不需要模型）：
//   - **零命中**：问过但库里什么都没有 —— 这是"该补语料"或"该换说法"的直接证据；
//   - **重复地问同一件事**：说明上一轮注入/召回没解决问题（同一条查询 ≥2 次）。
type FeedbackSummary struct {
	SinceMS    int64 `json:"since_ms"`
	Recalls    int   `json:"recalls"`
	Injects    int   `json:"injects"`
	ZeroHit    int   `json:"zero_hit"`    // 主动查询侧（分母 = Recalls）
	InjectZero int   `json:"inject_zero"` // 注入侧空注入（分母 = Injects），见下
	InjectedB  int64 `json:"injected_bytes"`
	// 形状拆分：机器问的指令体既不该进“人问的零命中率”，也不该进“该换说法”清单。
	// 两个字段都是「已包含在 Recalls / ZeroHit 里」的子集，方便调用方自己减。
	RecallsPrompt int `json:"recalls_prompt"`
	ZeroHitPrompt int `json:"zero_hit_prompt"`
	// InjectSkip / SkipReasons（v24）：探针输入预过滤拦下了多少、各原因几几条。
	// 这一档**不在** Injects 里（它根本没发查询），也不在 ZeroHit 里。
	InjectSkip  int            `json:"inject_skip"`
	SkipReasons map[string]int `json:"skip_reasons,omitempty"`
	// ShapeKnown=false 表示这库太老/窗口内没行，形状没算（别把 0 当结论）
	ShapeKnown bool `json:"shape_known"`
	// ByEntrance 按入口分：cli / mcp / hook / skill（v21 起才有值，旧行落进空串那一档，
	// 这里归到 cli 一起报 —— 报表不该因为"老行没记"多出一行空 key）。
	ByEntrance  map[string]int `json:"by_entrance,omitempty"`
	ZeroQueries []FeedbackStat `json:"zero_queries,omitempty"`
	Repeated    []FeedbackStat `json:"repeated,omitempty"`
}

// Summary 读 query_log / inject_log 汇总（读取不写库）。
func (d *DB) FeedbackSummaryOf(sinceMS int64, top int) (FeedbackSummary, error) {
	sum := FeedbackSummary{SinceMS: sinceMS}
	if top <= 0 {
		top = 5
	}
	// 零命中要按入口分开数（2026-12-01）：以前是一个 SUM(result_n=0) 跨所有 mode，
	// 而 Recalls 的分母又把 inject 排除在外 —— 于是 639 次注入里的 84 次空注入被算到了
	// “主动查询零命中率”头上（本机实测：召回 84 次 / 零命中 84 次，看上去像全军覆没）。
	//
	// 召回口径与 digest 一致：`doc`/`ent` 是**另一层检索**（外部文档/实体），不算“召回”。
	if err := d.r[0].QueryRow(`SELECT
		COALESCE(SUM(mode NOT IN ('inject','inject_skip','doc','ent')),0), COALESCE(SUM(mode = 'inject'),0),
		COALESCE(SUM(mode NOT IN ('inject','inject_skip','doc','ent') AND result_n = 0),0),
		COALESCE(SUM(mode = 'inject' AND result_n = 0),0) FROM query_log WHERE ts >= ?1`, sinceMS).
		Scan(&sum.Recalls, &sum.Injects, &sum.ZeroHit, &sum.InjectZero); err != nil {
		return sum, err
	}
	_ = d.r[0].QueryRow(`SELECT COALESCE(SUM(bytes),0) FROM inject_log WHERE ts >= ?1`, sinceMS).Scan(&sum.InjectedB)

	// 探针预过滤（v24）：这一档单独数，不进注入次数也不进零命中。
	// 它回答的是"零命中里有多少根本不是问题"——阶段 5 拍板要靠这个数对账。
	sum.SkipReasons = map[string]int{}
	if rows, err := d.r[0].Query(`SELECT COALESCE(skip_reason,''), COUNT(*) FROM query_log
		WHERE ts >= ?1 AND mode = 'inject_skip' GROUP BY 1 ORDER BY 2 DESC`, sinceMS); err == nil {
		for rows.Next() {
			var k string
			var n int
			if rows.Scan(&k, &n) == nil {
				if k == "" {
					k = "other"
				}
				sum.SkipReasons[k] = n
				sum.InjectSkip += n
			}
		}
		rows.Close()
	}

	// 入口分布（v21）：回答"模型为什么不主动查"之前，得先知道它到底从哪条路进来。
	// mode 过滤与上面的口径对齐（2026-12-08 审查 B1）：注入行也带 entrance=hook/mcp/cli，
	// 不过滤就会把"注入 767 次"算进"模型主动查了 767 次"的入口分布里 —— 那个结论直接反了。
	if rows, err := d.r[0].Query(`SELECT CASE WHEN COALESCE(entrance,'') = '' THEN 'cli' ELSE entrance END, COUNT(*)
		FROM query_log WHERE ts >= ?1 AND mode NOT IN ('inject','inject_skip','doc','ent') GROUP BY 1 ORDER BY 2 DESC`, sinceMS); err == nil {
		sum.ByEntrance = map[string]int{}
		for rows.Next() {
			var k string
			var n int
			if rows.Scan(&k, &n) == nil {
				sum.ByEntrance[k] = n
			}
		}
		rows.Close()
	}

	agg := func(where, having string) ([]FeedbackStat, error) {
		// 探针预过滤的留痕行不算"零命中查询"（根本没发查询）。
		rows, err := d.r[0].Query(`SELECT q, COUNT(*), COALESCE(SUM(result_n = 0),0), MAX(ts)
			FROM query_log WHERE ts >= ?1 AND mode <> 'inject_skip' AND q IS NOT NULL AND q <> '' AND `+where+`
			GROUP BY q `+having+` ORDER BY COUNT(*) DESC, MAX(ts) DESC LIMIT ?2`, sinceMS, top)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []FeedbackStat
		for rows.Next() {
			var s FeedbackStat
			if err := rows.Scan(&s.Q, &s.Times, &s.ZeroHits, &s.LastTS); err != nil {
				return out, err
			}
			out = append(out, s)
		}
		return out, rows.Err()
	}
	var err error
	if sum.ZeroQueries, err = agg(`result_n = 0`, ""); err != nil {
		return sum, err
	}
	if sum.Repeated, err = agg(`1 = 1`, "HAVING COUNT(*) >= 2"); err != nil {
		return sum, err
	}
	for i := range sum.ZeroQueries {
		sum.ZeroQueries[i].Shape = QueryShape(sum.ZeroQueries[i].Q)
	}
	for i := range sum.Repeated {
		sum.Repeated[i].Shape = QueryShape(sum.Repeated[i].Q)
	}

	// 形状分布：把窗口内非注入的查询全扫一遍（本机 14 天几百行），
	// 比在 SQL 里写字符串函数便宜，也不用加列。
	shapeRows, err := d.r[0].Query(`SELECT COALESCE(q,''), result_n = 0 FROM query_log
		WHERE ts >= ?1 AND COALESCE(q,'') <> '' AND mode NOT IN ('inject','inject_skip','doc','ent')`, sinceMS)
	if err != nil {
		return sum, err
	}
	defer shapeRows.Close()
	for shapeRows.Next() {
		var q string
		var zero bool
		if err := shapeRows.Scan(&q, &zero); err != nil {
			return sum, err
		}
		sum.ShapeKnown = true
		if QueryShape(q) != ShapePrompt {
			continue
		}
		sum.RecallsPrompt++
		if zero {
			sum.ZeroHitPrompt++
		}
	}
	if err := shapeRows.Err(); err != nil {
		return sum, err
	}
	sort.SliceStable(sum.Repeated, func(a, b int) bool { return sum.Repeated[a].Times > sum.Repeated[b].Times })
	return sum, nil
}

// OneLine 把摘要压成一行（doctor / maintain 输出用）。
func (s FeedbackSummary) OneLine() string {
	if s.Recalls+s.Injects == 0 {
		return "反馈日志：近期没有记录（inject/recall 会追加到 feedback.jsonl，维护时落库）"
	}
	zero := 0.0
	if s.Recalls > 0 {
		zero = float64(s.ZeroHit) / float64(s.Recalls) * 100
	}
	injectEmpty := 0.0
	if s.Injects > 0 {
		injectEmpty = float64(s.InjectZero) / float64(s.Injects) * 100
	}
	return fmt.Sprintf("反馈：召回 %d 次（零命中 %.0f%%）· 注入 %d 次（空 %.0f%%）/ %d KB",
		s.Recalls, zero, s.Injects, injectEmpty, s.InjectedB/1024)
}

// NoteHits 统计反馈日志里"笔记被召回"的次数：note id → 命中次数。
//
// 为什么走 query_log 而不是给 notes 加 hit_count：召回路径（inject/mcp）是只读打开的，
// 为了累加一个计数去抢写锁不值当；而 picked_ids 里本来就躺着 `note:<id>`，
// 维护时聚合一次就够（每分钟上百轮注入也不会漏）。
func (d *DB) NoteHits(sinceMS int64) (map[int64]int, error) {
	rows, err := d.R().Query(`SELECT COALESCE(picked_ids,'') FROM query_log
		WHERE ts >= ?1 AND picked_ids LIKE '%note:%'`, sinceMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var picked string
		if err := rows.Scan(&picked); err != nil {
			return out, err
		}
		for _, sid := range strings.Split(picked, ",") {
			sid = strings.TrimSpace(sid)
			if !strings.HasPrefix(sid, "note:") {
				continue
			}
			if id, err := strconv.ParseInt(strings.TrimPrefix(sid, "note:"), 10, 64); err == nil && id > 0 {
				out[id]++
			}
		}
	}
	return out, rows.Err()
}

// PromoteNotes 把命中次数达标的 provisional 笔记升为 accepted，返回升了几条。
//
// 为什么只升不降：降级（accepted → provisional）会让人确认过的结论突然减权，
// 而"这条到底还准不准"只有人能判。provisional 是机器自己定的档，命中多了说明
// 它确实在回答真问题 —— 这条规则只把机器的不确定性收敛掉。
func (d *DB) PromoteNotes(hits map[int64]int, minHits int) (int, error) {
	if d.w == nil {
		return 0, ErrReadOnly
	}
	if minHits <= 0 {
		minHits = 3
	}
	promoted := 0
	for id, n := range hits {
		if n < minHits {
			continue
		}
		res, err := d.w.Exec(`UPDATE notes SET state = 'accepted', updated_at = ?1
			WHERE id = ?2 AND state = 'provisional'`, NowMS(), id)
		if err != nil {
			return promoted, err
		}
		if rows, _ := res.RowsAffected(); rows > 0 {
			promoted++
		}
	}
	return promoted, nil
}

// ---- 查询入口（entrance 列）：这次查询是从哪儿进来的 ----
//
// 与下面那组 EntranceActive/Inject/All 是**两条轴**，别混：
//   - 这里回答"谁在问"（cli / mcp / hook / skill），写进 query_log.entrance；
//   - 那一组回答"报表看哪一侧"（主动查询 / 注入空块 / 全部），只出现在报表参数里。
//
// 为什么需要这条轴（2026-12-06）：近 14 天 inject 767 次 vs recall 22 次，看起来"模型从不主动查"，
// 可 MCP 与 skill 其实都走同一条 recall 路径 —— 不记入口，"没人用"和"用了但没记"分不开。
const (
	EntryCLI   = "cli"   // 人手动跑 CLI
	EntryMCP   = "mcp"   // 工具调用（pi / Claude / Codex...）
	EntryHook  = "hook"  // 钩子自动触发（每轮注入等）
	EntrySkill = "skill" // 技能里写明的调用（目前与 cli 同形，靠 MNEMO_ENTRY=skill 区分）
)

// NormalizeEntry 校验入口名（未知/空 → cli：CLI 是唯一默认会写日志的手动路径）。
func NormalizeEntry(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case EntryMCP:
		return EntryMCP
	case EntryHook:
		return EntryHook
	case EntrySkill:
		return EntrySkill
	default:
		return EntryCLI
	}
}

// ---- 入口（entrance）：零命中清单必须先分「谁在问」 ----
//
// 2026-12-06 查出来的真 bug：`mnemo feedback gaps` 的 SQL **一条 mode 过滤都没有**，
// 而 `FeedbackSummaryOf` 的召回口径明确排除 inject/doc/ent。于是"零命中清单"整张
// 都是**注入侧的空块**（真库实测：近 14 天 109 行零命中 100% 是 mode=inject；
// 主动查询零命中是 0/64）。两类问题的处置完全不同：
//   - 主动查询零命中 → 该补语料 / 该换说法（D3 原意）
//   - 注入空块       → 这一轮没找到相关会话（可能是库里没有，也可能是注入闸门/预算）
const (
	EntranceActive = "active" // 主动查询（recall/context/orient/…），排除 inject/doc/ent
	EntranceInject = "inject" // 注入侧空块
	EntranceAll    = "all"    // 不分入口（旧口径，仅用于对照）
)

// ---- 注入时机（hook）：同一段注入在不同时机给，"有没有被用"的分布完全不同 ----
//
// 为什么必须区分（2026-12-06）：`inject_log.hook` 长期恒为默认值 —— `mnemo inject` 根本没有
// `--hook` 参数，钩子/MCP 传不进来。于是"注入采纳率"把所有时机混成一锅：
// 会话开头那次注入本来就不可能马上被用（模型还没看到任务），每轮注入才谈得上采纳。
const (
	HookSessionStart = "session_start" // 会话开始（默认，历史行为）
	HookPerTurn      = "per_turn"      // 每轮提示前（pi / Claude Code 的钩子）
	HookMCP          = "mcp"           // MCP 工具调用（模型主动查）
	HookCLI          = "cli"           // 人手动 `mnemo inject`
)

// HookNames 合法取值（CLI 的 --hook 用它报错，别让拼错静默变成默认值）。
var HookNames = []string{HookSessionStart, HookPerTurn, HookMCP, HookCLI}

// NormalizeHook 校验注入时机（空/未知一律按 session_start —— 老行就是这么记的）。
func NormalizeHook(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	for _, h := range HookNames {
		if v == h {
			return h
		}
	}
	return HookSessionStart
}

// NormalizeEntrance 校验入口名（未知值按主动查询处理，不报错 —— 报表命令不该因拼错就罢工）。
func NormalizeEntrance(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case EntranceInject:
		return EntranceInject
	case EntranceAll:
		return EntranceAll
	default:
		return EntranceActive
	}
}
