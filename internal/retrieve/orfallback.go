package retrieve

// OR 兜底轮的「会话级实词覆盖」闸门。
//
// 为什么要有它：兜底能修召回（LongMemEval-S base 原句 hit@8 0/60 → 37/60），但兜底候选
// 的名次是 bm25 的"一个常用词命中就上榜"，真值会话常被一堆泛词会话压在 4~8 名。
// 覆盖闸门按「候选人会话里出现了查询的几成实词」过滤，等于给兜底轮补一层 AND-lite：
// 覆盖率阈值 0.4 是当前最优（2026-11-30 复扫，兜底轮深度 800 之后）：0.4 → hit@1 27/hit@8 45/R@8 0.619，
// 0.5 → 27/43/0.607，0.3 → 23/43/0.594。阈值越低召回越宽、名次越差，反之越严越容易把"覆盖刚够"的真值剔掉。
//
// 它**治不了弃答**（这一条别搞错）：外部集的弃答题是「话题在、答案不在」，会话里该话题的
// 词一个不少，覆盖率天然达标 —— 四档覆盖率（40/60/80/100%）弃答假阳性全是 22/25。
// 弃答要的是「答性置信度」（bm25 顶端分数比 / 稀有词 / 向量相似度下限），不是词面覆盖。
//
// 只作用于英文分支（中文老行为一位不动，见 orFallbackOK）。

import (
	"context"
	"math"
	"strings"
	"unicode/utf8"
)

// isASCIIWord 纯 ASCII 字母/数字/撇号，用于把中文词挡在英文闸门外面。
func isASCIIWord(w string) bool {
	if w == "" {
		return false
	}
	for _, r := range w {
		if r > 127 {
			return false
		}
	}
	return true
}

// contentTerms 查询里的英文实词（去虚词、去短词、去纯数字，去重保序，最多 8 个）。
func contentTerms(norm string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.Fields(norm) {
		w = strings.ToLower(strings.Trim(w, `.,:;!?'"`))
		// 只看英文实词：这条闸门只服务英文分支，中文走原来的 bigram 路。
		// 用 rune 数判定，别用 len(w)（那是字节数，"构建" 会被当成 6 个字符混进来）。
		if !isASCIIWord(w) || utf8.RuneCountInString(w) < 3 || orStopwords[w] || seen[w] {
			continue
		}
		digit := true
		for _, r := range w {
			if r < '0' || r > '9' {
				digit = false
				break
			}
		}
		if digit {
			continue
		}
		seen[w] = true
		out = append(out, w)
		if len(out) == 8 {
			break
		}
	}
	return out
}

// coverageFilter 按「会话级实词覆盖」过滤兜底轮候选。
//
// 会话级而不是事件级：答案常散在同一会话的几轮里，事件级会把它切碎。
// 覆盖不够的会话整体剔除；全被剔光就返回空 → 上层早退（这题不注入）。
func (r *Recaller) coverageFilter(ctx context.Context, norm string, results [][]int64) ([][]int64, error) {
	terms := contentTerms(norm)
	if len(terms) < 2 {
		return results, nil
	}
	need := int(math.Ceil(float64(len(terms)) * envFloat("MNEMO_OR_COVER_MIN", 0.4)))
	if need < 2 {
		need = 2
	}
	ids := map[int64]bool{}
	for _, list := range results {
		for _, id := range list {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return results, nil
	}
	args := make([]any, 0, len(ids))
	for id := range ids {
		args = append(args, id)
	}
	rows, err := r.db.R().QueryContext(ctx,
		`SELECT id, session_id, text_norm FROM events WHERE id IN (?`+strings.Repeat(",?", len(args)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessTerms := map[string]map[string]bool{}
	eventSess := map[int64]string{}
	for rows.Next() {
		var id int64
		var sid, text string
		if err := rows.Scan(&id, &sid, &text); err != nil {
			return nil, err
		}
		eventSess[id] = sid
		set := sessTerms[sid]
		if set == nil {
			set = map[string]bool{}
			sessTerms[sid] = set
		}
		low := strings.ToLower(text)
		for _, t := range terms {
			if !set[t] && strings.Contains(low, t) {
				set[t] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	for sid, set := range sessTerms {
		if len(set) >= need {
			keep[sid] = true
		}
	}
	out := make([][]int64, len(results))
	for i, list := range results {
		for _, id := range list {
			if keep[eventSess[id]] {
				out[i] = append(out[i], id)
			}
		}
	}
	return out, nil
}
