package retrieve

import "strings"

// 时间推理检索侧（P5，2026-12-26）：
//
//   - `Options.AsOf`（`recall --as-of` / `inject --as-of`）：只看那一刻已经存在的东西
//     （会话按 started_at、笔记按 created_at）；事实层走 `FactsOfSessionsAt`，
//     与 `fact ls --at` 同一条时间轴（valid_at <= at && (invalid_at = 0 || invalid_at > at)）。
//   - `MNEMO_TEMPORAL_RERANK`（默认 0 = 关）：查询带时间方向词时按会话时间重排
//     （first/earliest/最早 → 旧在前；last/latest/recent/最近 → 新在前）。
//     默认关 = 不改变任何排序（八套/在册集一位不动）；只有显式旋钮才启用。
func temporalRerankOn() bool { return envInt("MNEMO_TEMPORAL_RERANK", 0) == 1 }

// temporalDirection 查询里的时间方向：-1 = 旧在前，+1 = 新在前，0 = 没提。
//
// 中文方向词按子串（无词边界）；英文方向词按**词元等值**比较 —— 裸子串会让
// elastic/plastic/blast 命中 "last"，开启时间重排时静默改掉相关度排序（2026-12-29 审计）。
func temporalDirection(query string) int {
	q := strings.ToLower(query)
	for _, w := range []string{"最初", "最早", "以前", "之前", "一开始"} {
		if strings.Contains(q, w) {
			return -1
		}
	}
	for _, w := range []string{"最近", "最新", "之后", "后来"} {
		if strings.Contains(q, w) {
			return 1
		}
	}
	words := strings.FieldsFunc(q, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_')
	})
	has := func(w string) bool {
		for _, x := range words {
			if x == w {
				return true
			}
		}
		return false
	}
	for _, w := range []string{"earliest", "first", "oldest"} {
		if has(w) {
			return -1
		}
	}
	// 屈折形式也认：词元匹配后丢了 recently（以前裸子串能命中）→ 「最近」类的英文问法不重排
	for _, w := range []string{"latest", "last", "recent", "recently", "newest"} {
		if has(w) {
			return 1
		}
	}
	// 多词短语 "most recent"（相邻词对）
	for i := 0; i+1 < len(words); i++ {
		if words[i] == "most" && words[i+1] == "recent" {
			return 1
		}
	}
	return 0
}

// filterAsOf 丢掉 as-of 时刻之后才出现的东西（会话按 started_at；笔记按 created_at）。
// 伪会话里的 page/doc 与 Tail 文档没有可靠时间轴，保持原样。
func (r *Recaller) filterAsOf(hits []Hit, at int64) []Hit {
	kept := hits[:0]
	for _, h := range hits {
		if h.Tail {
			kept = append(kept, h)
			continue
		}
		if id := noteID(h.SessionID); id > 0 {
			if n, err := r.db.NoteByID(id); err == nil && n != nil && n.CreatedAt > at {
				continue
			}
			kept = append(kept, h)
			continue
		}
		if isPseudoID(h.SessionID) {
			kept = append(kept, h)
			continue
		}
		if h.StartedAt > at {
			continue
		}
		kept = append(kept, h)
	}
	return kept
}

// temporalRerank 只重排真实会话命中（伪会话/尾挂文档保持原位），按 started_at 方向排序。
func temporalRerank(hits []Hit, dir int) []Hit {
	if dir == 0 || len(hits) < 2 {
		return hits
	}
	idx := make([]int, 0, len(hits))
	for i, h := range hits {
		if !h.Tail && !isPseudoID(h.SessionID) {
			idx = append(idx, i)
		}
	}
	if len(idx) < 2 {
		return hits
	}
	part := make([]Hit, len(idx))
	for k, i := range idx {
		part[k] = hits[i]
	}
	stableSort(part, func(a, b Hit) bool {
		if dir < 0 {
			return a.StartedAt < b.StartedAt
		}
		return a.StartedAt > b.StartedAt
	})
	for k, i := range idx {
		hits[i] = part[k]
	}
	return hits
}
