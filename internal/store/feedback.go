package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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
func LogActive(dbPath, mode, q, project string, resultN, bytes, latencyMS int, sids []string) {
	if dbPath == "" || !FeedbackEnabled() {
		return
	}
	if len(sids) > 5 {
		sids = sids[:5]
	}
	_ = AppendFeedback(FeedbackPath(dbPath), FeedbackRow{
		Kind: "recall", Mode: mode, Q: q, Project: project,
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
}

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
		if _, err := tx.Exec(`INSERT INTO query_log(ts, mode, q, project, result_n, bytes, latency_ms, picked_ids)
			VALUES(?1,?2,?3,?4,?5,?6,?7,?8)`, row.TS, mode, row.Q, nullIfEmpty(row.Project),
			row.ResultN, row.Bytes, row.LatencyMS, nullIfEmpty(strings.Join(row.Sids, ","))); err != nil {
			return 0, err
		}
		if row.Kind == "inject" {
			hook := row.Hook
			if hook == "" {
				hook = "session_start"
			}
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
	return n, nil
}

// FeedbackStat 一个查询的聚合（反馈摘要用）。
type FeedbackStat struct {
	Q        string `json:"q"`
	Times    int    `json:"times"`
	ZeroHits int    `json:"zero_hits"`
	LastTS   int64  `json:"last_ts"`
}

// FeedbackSummary 反馈摘要：近 since 毫秒内注入/召回的分布与最该看的几条。
//
// "最该看"的两个信号（都不需要模型）：
//   - **零命中**：问过但库里什么都没有 —— 这是"该补语料"或"该换说法"的直接证据；
//   - **重复地问同一件事**：说明上一轮注入/召回没解决问题（同一条查询 ≥2 次）。
type FeedbackSummary struct {
	SinceMS     int64          `json:"since_ms"`
	Recalls     int            `json:"recalls"`
	Injects     int            `json:"injects"`
	ZeroHit     int            `json:"zero_hit"`    // 主动查询侧（分母 = Recalls）
	InjectZero  int            `json:"inject_zero"` // 注入侧空注入（分母 = Injects），见下
	InjectedB   int64          `json:"injected_bytes"`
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
		COALESCE(SUM(mode NOT IN ('inject','doc','ent')),0), COALESCE(SUM(mode = 'inject'),0),
		COALESCE(SUM(mode NOT IN ('inject','doc','ent') AND result_n = 0),0),
		COALESCE(SUM(mode = 'inject' AND result_n = 0),0) FROM query_log WHERE ts >= ?1`, sinceMS).
		Scan(&sum.Recalls, &sum.Injects, &sum.ZeroHit, &sum.InjectZero); err != nil {
		return sum, err
	}
	_ = d.r[0].QueryRow(`SELECT COALESCE(SUM(bytes),0) FROM inject_log WHERE ts >= ?1`, sinceMS).Scan(&sum.InjectedB)

	agg := func(where, having string) ([]FeedbackStat, error) {
		rows, err := d.r[0].Query(`SELECT q, COUNT(*), COALESCE(SUM(result_n = 0),0), MAX(ts)
			FROM query_log WHERE ts >= ?1 AND q IS NOT NULL AND q <> '' AND `+where+`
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
