package store

import (
	"sort"
	"strconv"
	"strings"
)

// 候选对分类（B2 方案 1，2026-11-29）。
//
// 出发点（实测 §111-112）：让模型"自由找关系"时，密度卡在 0.3、精度卡在 55~71%，
// 换模型/换素材/扩实体都一样。文献给的解释很直接（arXiv 2408.13889）：LLM 在开放抽取里
// 被"无关系的实体对"分散注意力 → 先算候选对、让模型只做**四选一或 none**，
// 比让它自己找边高一个档。
//
// 我们本地已经有两样别人没有的东西：实体层（2437 个实体）与 event 级原文。
// 于是候选是这样算出来的（全程零模型）：
//  1. 取这个会话的**结论**（active 事实的 subject+claim）、卡（title/digest/keywords）、笔记；
//  2. 切句 → 只留含"关系谓词"（依赖/换成/跑在/因为…）的句子；
//  3. 句内匹配**已知实体**（两端都必须是库里已有的实体，长度 ≥3）；
//  4. **证据必须是真 event**：事实用它自己的 event_ids；卡片/笔记的句子回 events 里
//     按 40/30/20 字窗口找原文 —— 找不到就不算候选（宁可少，不要假证据）。
//
// 这样导入侧只需要"序号 → 类型"，from/to/evidence 全由我们给，模型编不出一对不存在的边。

// RelCandidate 一对候选实体 + 支撑句 + 出处。
type RelCandidate struct {
	From     int64
	To       int64
	Ev       int64
	Sentence string
	FromKey  string
	ToKey    string
	FromKind string
	ToKind   string
}

// relPredicates 关系谓词（用于"这句像不像在讲关系"的廉价过滤）。
//
// 刻意只放**能在句子里直接判读方向/类型**的词，不加"用/走/配"这种泛词：
// 实测泛词把候选从 132 撑到 3099，但多出来的全是"相关但不是关系"，正是 B2 栽的那个坑。
var relPredicates = []string{
	"依赖", "基于", "换成", "改为", "改到", "取代", "替代", "迁移", "升级", "更新为", "改名",
	"跑在", "运行在", "部署在", "监听", "端口", "宿主",
	"因为", "原因", "根因", "导致", "引起", "由于",
}

// relMaxSentences / relMaxPairsPerSession 控制单会话的素材体量（payload 目标 ≤2 KB）。
const (
	relMaxSentences        = 24
	relMaxPairsPerSentence = 6
)

type relMatchEnt struct {
	ID   int64
	Kind string
	Key  string
	Low  string
}

// relMatchEnts 载入**本会话**的实体匹配表。
//
// 为什么限定会话范围（第一版是全网表，实测 26 条候选里有 19 条被导入侧判成 bad_entity）：
// 句子里出现的字符串可能在库里是**另一个会话**（或文档段）抽出来的实体，它没有本会话的
// mention —— 导入校验（"两端必须是本会话提到的实体"）会全部拒收。用会话范围的实体表，
// 候选天然可入库，也省掉一层"看起来对、导不进"的迷茫。
func (d *DB) relMatchEnts(sid string) ([]relMatchEnt, error) {
	rows, err := d.R().Query(`SELECT DISTINCT e.id, e.kind, e.key
		FROM entity_mentions m JOIN entities e ON e.id = m.entity_id
		WHERE m.session_id = ?1`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []relMatchEnt
	for rows.Next() {
		var e relMatchEnt
		if err := rows.Scan(&e.ID, &e.Kind, &e.Key); err != nil {
			return nil, err
		}
		e.Low = strings.ToLower(e.Key)
		if len([]rune(e.Key)) < 3 {
			continue // 两字符的键（`go`、`uv`）句内命中太多，收益低于噪声
		}
		// 退化键：`~/.`（path 正则的尾巴）、`extensions/`（末尾斜杠）。它们句内几乎必然命中，
		// 会产生"每一对都带它"的假候选（实测 payload 里 3 对全是它）。
		if strings.ContainsAny(e.Key, "*{}<>") {
			continue
		}
		switch e.Key[len(e.Key)-1] {
		case '.', '/', '-', '_', ':', ',':
			continue
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// relSplitSentences 切句：中文标点与换行；不切英文句号（会把 `v0.9.1`、`a/b.md` 切碎）。
func relSplitSentences(text string) []string {
	fields := strings.FieldsFunc(text, func(r rune) bool {
		return r == '。' || r == '；' || r == ';' || r == '\n'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if len([]rune(f)) < 8 {
			continue
		}
		// 表格行/分隔行不是句子：卡片摘要里大量是 markdown 表格，
		// 在那种"句子"上判关系等于让模型看一堆 `| ✓ |`（实测 17~19 号候选全来自同一条表格）。
		if strings.Count(f, "|") >= 2 || strings.Contains(f, "---") {
			continue
		}
		out = append(out, f)
	}
	return out
}

// hasRelPredicate 这句里有没有关系谓词。
func hasRelPredicate(s string) bool {
	for _, w := range relPredicates {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// RelCandidates 算一个会话的候选对（零模型）。
func (d *DB) RelCandidates(sid string) ([]RelCandidate, error) {
	ents, err := d.relMatchEnts(sid)
	if err != nil {
		return nil, err
	}
	type src struct {
		text string
		evs  []int64 // 事实自带的出处；卡片/笔记为空（靠回原文找）
	}
	var srcs []src
	// 事实：subject + claim，带自己的 event_ids
	rows, err := d.R().Query(`SELECT COALESCE(subject_raw,'') || ' ' || claim, COALESCE(event_ids,'')
		FROM facts WHERE session_id = ?1 AND state = 'active'`, sid)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var text, evs string
		if err := rows.Scan(&text, &evs); err != nil {
			rows.Close()
			return nil, err
		}
		srcs = append(srcs, src{text: text, evs: parseEventIDs(evs)})
	}
	rows.Close()
	// 卡与笔记：没有 event id，靠"回原文找句子"拿到真证据
	for _, q := range []string{
		`SELECT title || ' ' || digest || ' ' || keywords FROM cards WHERE session_id = ?1`,
		// 会话 id 可能是八位短写（见 forget 同一处注释）：前缀也要认，否则"这个会话的历史结论"
		// 会静默少一半，候选集跟着变稀。
		`SELECT text FROM notes WHERE source_session = ?1
		    OR (length(source_session) >= 8 AND length(source_session) < length(?1) AND ?1 LIKE source_session || '%')`,
	} {
		rs, err := d.R().Query(q, sid)
		if err != nil {
			continue
		}
		for rs.Next() {
			var text string
			if err := rs.Scan(&text); err != nil {
				rs.Close()
				return nil, err
			}
			srcs = append(srcs, src{text: text})
		}
		rs.Close()
	}

	var out []RelCandidate
	seen := map[string]bool{}
	sentences := 0
	for _, s := range srcs {
		for _, sent := range relSplitSentences(s.text) {
			if !hasRelPredicate(sent) {
				continue
			}
			low := strings.ToLower(sent)
			var hit []relMatchEnt
			for _, e := range ents {
				if strings.Contains(low, e.Low) {
					hit = append(hit, e)
				}
			}
			// 去掉**被更长命中包含**的实体：`~/.local/bin` 是 `~/.local/bin/pi` 的前缀，
			// `deepseek-v4-fl` 是 `deepseek-v4-flash-vision` 的前缀 —— 不去重会生成
			// "自己跟自己"的伪候选（实测 10 对里有 3 对是前缀对）。
			sort.SliceStable(hit, func(i, j int) bool { return len(hit[i].Key) > len(hit[j].Key) })
			kept := hit[:0]
			for _, e := range hit {
				dup := false
				for _, k := range kept {
					if strings.Contains(k.Low, e.Low) {
						dup = true
						break
					}
				}
				if !dup {
					kept = append(kept, e)
				}
			}
			hit = kept
			if len(hit) < 2 {
				continue
			}
			// 证据：事实自带优先；卡片/笔记回 events 找原文（找不到就整句丢掉）
			ev := int64(0)
			if len(s.evs) > 0 {
				ev = s.evs[0]
			} else if v, ok := d.eventIDByQuote(sid, sent); ok {
				ev = v
			}
			if ev == 0 {
				continue
			}
			if len(hit) > relMaxPairsPerSentence {
				hit = hit[:relMaxPairsPerSentence]
			}
			for i := 0; i < len(hit); i++ {
				for j := i + 1; j < len(hit); j++ {
					a, b := hit[i], hit[j]
					k := a.Key + "\x00" + b.Key
					if seen[k] {
						continue
					}
					seen[k] = true
					out = append(out, RelCandidate{
						From: a.ID, To: b.ID, Ev: ev, Sentence: sent,
						FromKey: a.Key, ToKey: b.Key, FromKind: a.Kind, ToKind: b.Kind,
					})
				}
			}
			sentences++
			if sentences >= relMaxSentences {
				return out, nil
			}
		}
	}
	return out, nil
}

// eventIDByQuote 用句子的原文片段在本会话的 events 里找回 event id（"证据必须是真原文"）。
//
// 窗口从 40 字缩到 20 字：卡片/笔记的文本是从事件里摘的，通常能原样找到；
// 找不到就说明这句是模型/人工改写过的话，**不算候选**（没有证据的边比没有边更糟）。
func (d *DB) eventIDByQuote(sid, sent string) (int64, bool) {
	runes := []rune(sent)
	for _, n := range []int{40, 30, 20} {
		if len(runes) < n {
			continue
		}
		step := n / 2
		if step < 1 {
			step = 1
		}
		for i := 0; i+n <= len(runes); i += step {
			win := string(runes[i : i+n])
			var id int64
			err := d.R().QueryRow(`SELECT id FROM events WHERE session_id = ?1 AND text LIKE '%'||?2||'%' LIMIT 1`,
				sid, win).Scan(&id)
			if err == nil && id > 0 {
				return id, true
			}
		}
	}
	return 0, false
}

// parseEventIDs 解析 facts.event_ids（逗号分隔）。
func parseEventIDs(s string) []int64 {
	var out []int64
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if id, err := strconv.ParseInt(part, 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// RelCandidateSessions 有候选对的会话（按卡新→旧；limit 0 = 全部）。
//
// 口径：先算候选再判有没有，所以这里要遍历有卡的会话 —— 会话数 ~420，单会话几十毫秒，
// 一次导出几秒钟，可以接受（比"导出后才知道是空的"强）。
func (d *DB) RelCandidateSessions(minEvents, limit int) (map[string][]RelCandidate, error) {
	all, err := d.SessionsWithCards(minEvents, 0)
	if err != nil {
		return nil, err
	}
	out := map[string][]RelCandidate{}
	for _, sid := range all {
		cs, err := d.RelCandidates(sid)
		if err != nil {
			return nil, err
		}
		if len(cs) == 0 {
			continue
		}
		out[sid] = cs
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}
