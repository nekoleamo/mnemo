package retrieve

// 名次层重排：按「会话级实词覆盖」重排头部命中（不改分数、不改候选集）。
//
// 为什么需要它：兜底把候选补宽之后，仍有 13/60 题的正确会话落在 2~8 名 ——
// 而这 13 题里 **9 题 gold 的实词覆盖比当时的第一名高**（另有 2 题相等），
// 也就是说排序把"更贴近查询"的会话压在了后面。bm25 名次只反映单条事件的词频，
// 长会话里一堆泛词就能压过真正回答问题的那条。
//
// 纪律（照抄标题通道的教训）：
//  1. **只在名次层动**，不改分数、不加通道 —— 加法通道会淹没量纲（见 MNEMO_PRIOR_SYNTH 的实验）；
//  2. **只动头部**（默认前 20 名），尾部本来就没人看；
//  3. **必须有查询类闸门**：只在「英文、≥4 词、≥2 个实词、不含标识符/路径字符」的查询上启用。
//     精确标识符类查询要的是逐字命中，覆盖度只会帮倒忙（needles 集就是这么掉下去的）。

import (
	"context"
	"math"
	"sort"
	"strings"
)

// covRerankOK 查询类闸门（与 orFallbackOK 的英文分支同形，但独立开关）。
func covRerankOK(query, norm string) bool {
	if envInt("MNEMO_COV_RERANK", 1) == 0 {
		return false
	}
	// 必须看起来是「一句人话的问题」：带问号。实测这一条是分水岭 ——
	// 外部集 LongMemEval 的问句 60/60 带问号，而本机英文评测集（en-80 / en-holdout，都是
	// 关键词串）只有 16/60 与 2/60；不加这条闸门，覆盖重排会把它们的 hit@1 从 37/29 打到 27/17。
	// 短查询（2~3 词、纯 ASCII）=「标识符 / 配置项」的形状（`defaultModel settings`），
	// **不要求问号**，也不受下面那条 4 词下限约束。
	// 为什么（2026-12-08，multi-pages）：多证据集全部是 1~5 词的英文标识符查询、一个问号都没有，
	// 于是覆盖重排从来不在它上面开火；放开后 hit@1 7→8、hit@3 10→12、MRR 0.61→0.67（base 0.57→0.63）。
	// 而 12~20 词的 en-80 / en-holdout 走的还是"带问号才重排"那条老路，一位不动（这一点必须
	// 量：把它们也放进来会掉 18 条 @1）。
	shortEN := envInt("MNEMO_COV_RERANK_SHORT_EN", 1) == 1 && isShortENQuery(norm)
	if !strings.Contains(query, "?") && envInt("MNEMO_COV_RERANK_QONLY", 1) == 1 && !shortEN {
		return false
	}
	if longCJKQuery(norm) || strings.ContainsAny(norm, "/\\_=()$[]{}<>|;") {
		return false
	}
	words := strings.Fields(norm)
	if len(words) < envInt("MNEMO_COV_RERANK_MIN_WORDS", 4) && !shortEN {
		return false
	}
	return len(contentTerms(norm)) >= 2
}

// covRerankShortWords 短查询的词数上限（2~3 词）：再多就是"一句话"，该走问号那条闸。
const covRerankShortWords = 3

// isShortENQuery 只用来给覆盖重排开一道口子，不参与打分：短、纯 ASCII（可带数字与 . - '）。
func isShortENQuery(norm string) bool {
	words := strings.Fields(norm)
	if len(words) < 2 || len(words) > covRerankShortWords {
		return false
	}
	for _, r := range norm {
		switch {
		case r == ' ' || r == '-' || r == '.' || r == '\'':
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
		default:
			return false
		}
	}
	return true
}

// sessionCoverage 一批会话各自的「实词覆盖比例」（会话里出现过的查询实词 / 实词总数）。
// 一次查询取回整段文本，成本与命中条数成正比（只在头部 20 条上跑）。
func (r *Recaller) sessionCoverage(ctx context.Context, terms []string, sids []string, qs *queryState) (map[string]float64, error) {
	seen, err := r.sessionTermHits(ctx, terms, sids, qs, nil)
	if err != nil || len(seen) == 0 {
		return map[string]float64{}, err
	}
	out := make(map[string]float64, len(sids))
	for _, sid := range sids {
		out[sid] = float64(len(seen[sid])) / float64(len(terms))
	}
	return out, nil
}

// idfCoverage 按"词在头部语料里有多稀有"加权的覆盖率（`MNEMO_COV_RERANK_IDF=1`）。
//
// 为什么需要（2026-12-05 查 en-80 掉的 4 条）：被覆盖重排顶上去的不是答案，而是
// **话很多的通用会话**（"将剩余待办全部开发完成…""跑 docs/VERIFY.md 真机清单"）——
// 它们把问题里的常用词（命令/测试/清单）全占了，而真正答案只含少数几个词。
// 所以覆盖度要按"这个词在头部有几条会话提到"折价：谁都能命中的词几乎不贡献分数。
//
// df 只在**头部这几十条**里算（不查全库）：多一次全库统计要多几十毫秒，而头部窗口
// 已经足够区分"泛词 vs 特征词"。
func idfCoverage(seen map[string]bool, terms []string, df map[string]int, n int) float64 {
	if len(terms) == 0 || n <= 0 {
		return 0
	}
	var num, den float64
	for _, t := range terms {
		// 平滑 idf：ln(1 + n/df)。df 越大越接近 0；只在头部出现一次的词权重最高。
		d := df[t]
		if d < 1 {
			d = 1
		}
		w := math.Log(1 + float64(n)/float64(d))
		den += w
		if seen[t] {
			num += w
		}
	}
	if den == 0 {
		return 0
	}
	return num / den
}

// sessionTermHits 逐词命中矩阵：session → 命中的词集合。sessionCoverage 与 idfCoverage 共用。
//
// weights 非空时额外算事件级的**加权**最大覆盖（词频闸门用）：按同一套词权重取
// 「单条事件内命中的权重和 / 总权重」的最大值 —— 不用会话级 union，否则巨型会话把词
// 分散在不同事件里也能拿到 1.0（2026-12-29 审查）。
func (r *Recaller) sessionTermHits(ctx context.Context, terms []string, sids []string, qs *queryState, weights map[string]float64) (map[string]map[string]bool, error) {
	if len(terms) == 0 || len(sids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(sids))
	for _, sid := range sids {
		args = append(args, sid)
	}
	rows, err := r.db.R().QueryContext(ctx,
		`SELECT session_id, text_norm FROM events WHERE session_id IN (?`+
			strings.Repeat(",?", len(args)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]map[string]bool{}
	// 逐查询清零：这两个 map 是「本次查询」的口径，Recaller 在 MCP 进程里是长命的、
	// 而且**被并发复用** —— 挂字段既会串味（语义），又会 `concurrent map writes`（崩进程）。
	// 现在它们随查询传进来（见 qstate.go）；qs == nil 的旁路调用给一份临时状态，用完就扔。
	if qs == nil {
		qs = newQueryState()
	}
	evN := map[string]int{}
	wTotal := 0.0
	if weights != nil {
		wTotal = weightsTotal(weights)
	}
	for rows.Next() {
		var sid, text string
		if err := rows.Scan(&sid, &text); err != nil {
			return nil, err
		}
		evN[sid]++
		set := seen[sid]
		if set == nil {
			set = map[string]bool{}
			seen[sid] = set
		}
		// 单条事件内的命中数：事件级覆盖用它（`MNEMO_COV_RERANK_EVENT=1`）。
		// 为什么需要：会话级 union 会让**超大会话**占尽便宜 —— 实测 en-80 被顶到第 1 名的
		// 都是 840~1777 条事件 / 0.5~1.1 MB 的巨型会话（真值只有 59~139 条），
		// 它们"含所有词"是必然的，跟相关度没关系。
		inEv := 0
		wEv := 0.0
		for _, t := range terms {
			if strings.Contains(text, t) {
				inEv++
				if weights != nil {
					wEv += weights[t]
				}
			}
		}
		// 上面每轮查询已经初始化过 map，这里不必再判空
		if f := float64(inEv) / float64(len(terms)); f > qs.evCovMax[sid] {
			qs.evCovMax[sid] = f
		}
		if weights != nil && wTotal > 0 {
			if f := wEv / wTotal; f > qs.evCovWMax[sid] {
				qs.evCovWMax[sid] = f
			}
		}
		// text_norm 已经是 store.Normalize（unicode 小写）的产物，再 ToLower 一次纯是浪费：
		// 实测头部 40 条时这一行占整个覆盖查询 11 ms 里的 9 ms（2.7 MB 文本各复制一份）。
		// 匹配行为一位不变：contentTerms 也把词转小写，两边同一套口径。
		for _, t := range terms {
			if !set[t] && strings.Contains(text, t) {
				set[t] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	qs.evCount = evN
	return seen, nil
}

// coverageRerank 头部按覆盖度稳定重排：覆盖高的靠前，同覆盖保持原名次。
// 返回值是新的切片（原 Hits 顺序不被就地修改，便于对比/回滚）。
func (r *Recaller) coverageRerank(ctx context.Context, query, norm string, hits []Hit, qs *queryState) ([]Hit, error) {
	top := envInt("MNEMO_COV_RERANK_TOP", 20)
	if top > len(hits) {
		top = len(hits)
	}
	if top < 2 || !covRerankOK(query, norm) {
		return hits, nil
	}
	// 只在"没把握的地带"重排：第一名是 weak（只有兜底轮支撑）时才动。
	// 有精确/语义通道支撑的第一名不动 —— 那些是"本来就有把握"的命中，覆盖度掺进来
	// 反而会把答案不复述问句的会话挤掉（本机 en-80 实测 3 题由对变错、hit@1 37→34）。
	// 两道闸（2026-12-05 定档）：
	//   `TOP1_MAX_COV=0.5`（默认）—— **第一名自己覆盖 ≥0.5 就不重排**。这是真正的准入闸：
	//     en-80（英文关键词 × 中文会话）的第一名覆盖率本来就高 → 不重排，躲开"谁重复得多"的伪相关；
	//     LoCoMo（英文问英文料）的第一名多是向量挑的、只沾部分问句 → 重排。
	//   `WEAK_ONLY=0`（默认）—— 旧的"只有兜底轮支撑才重排"改为默认关：多跳题的第一名常有向量
	//     支撑、按旧闸永远不重排，正是那里丢分最多（LoCoMo cat1 hit@1 77→90）。
	//   `GATE=1` 是另一条对照档（"第一名没有精确词法支撑才重排"）实测不如覆盖率闸，留作 A/B。
	//
	// ⚠ 上面与下面出现的 "en-80 43→38 / 43→39" 都是在 **evCovMax 跨查询串味**的实现上量的
	// （2026-12-05 晚修）：一个进程跑完整个集时，前一条问题的覆盖率会串到后一条。修掉之后同一份
	// 快照复测是 **43→42**（只掉 1 条，@8 仍 54、假阳性 0）—— 方向不变，幅度大部分是那个 bug 的。
	// 修它的收益不止 en-80：`bench eval` 与线上 MCP 都是长命进程，串味一直在悄悄换排序。
	if envInt("MNEMO_COV_RERANK_GATE", 0) == 1 {
		if hasExactLane(hits[0]) {
			return hits, nil
		}
	} else if envInt("MNEMO_COV_RERANK_WEAK_ONLY", 0) == 1 && !hits[0].Weak {
		return hits, nil
	}
	terms := contentTerms(norm)
	// 多跳词频闸门（P3，`MNEMO_MULTIHOP_TERM_MIN_DF` > 0 才开；默认关 = 不查全库、不改排序）。
	var termW map[string]float64
	if multihopGateActive() && len(terms) > 0 {
		df, derr := r.corpusDF(ctx, terms)
		if derr != nil {
			return hits, nil // 统计失败就不重排（增强位不能拖垮召回）
		}
		termW = termWeights(terms, df, multihopMinDF(), multihopTermW())
		if termW == nil {
			return hits, nil // 全部实词都是泛词 → 没可用信号，不重排
		}
	}
	sids := make([]string, 0, top)
	for _, h := range hits[:top] {
		if strings.Contains(h.SessionID, ":") {
			continue // note:/page:/doc: 伪会话没有 events 文本，不参与
		}
		sids = append(sids, h.SessionID)
	}
	seen, err := r.sessionTermHits(ctx, terms, sids, qs, termW)
	if err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return hits, nil
	}
	cov := make(map[string]float64, len(sids))
	evLevel := envInt("MNEMO_COV_RERANK_EVENT", 1) == 1
	for _, sid := range sids {
		if evLevel {
			cov[sid] = qs.covMax(sid) // 单条事件内的最大覆盖（大会话不再占便宜）
			continue
		}
		cov[sid] = float64(len(seen[sid])) / float64(len(terms))
	}
	// 词频闸门（泛词权重 = MNEMO_MULTIHOP_TERM_W）：事件级口径取单事件最大**加权**覆盖
	// （不再用会话级 union 整块覆盖，也不丢掉后面的 SIZE_P 归一，2026-12-29 审查）。
	if termW != nil {
		for _, sid := range sids {
			if evLevel {
				cov[sid] = qs.covWMax(sid)
			} else {
				cov[sid] = weightedCoverage(seen[sid], termW)
			}
		}
	}
	// 会话长度归一（`MNEMO_COV_RERANK_SIZE_P`，默认 0 = 关）。
	//
	// 为什么需要（2026-12-05 解剖 en-80 掉的那 4 条）：事件级覆盖取的是「n 条事件里最大的那条」，
	// 而**事件越多，最大值天然越高** —— 这是纯统计偏差，不是相关度。实测被顶到第一名的是
	// 1549 / 1301 / 376 条事件（0.9 / 0.65 / 0.19 MB）的巨型会话，真值是 168 / 315 / 210 条。
	// 归一口径：`cov *= (头部窗口中位数事件数 / 该会话事件数)^p` ——
	// 以**本次头部窗口**为参照（不查全库），比窗口内median大就降权，幂次 p 控制强度。
	if p := envFloat("MNEMO_COV_RERANK_SIZE_P", 0); p > 0 && evLevel {
		counts := make([]int, 0, len(sids))
		for _, sid := range sids {
			if n := qs.eventCount(sid); n > 0 {
				counts = append(counts, n)
			}
		}
		if med := medianInt(counts); med > 0 {
			for _, sid := range sids {
				if n := qs.eventCount(sid); n > 0 {
					cov[sid] *= math.Pow(float64(med)/float64(n), p)
				}
			}
		}
	}
	// 稀有度加权（`MNEMO_COV_RERANK_IDF=1`）：泛词（人人都含）几乎不贡献分数，
	// 专治"话很多的通用会话把常用词全占住"（2026-12-05 查 en-80 掉的那 4 条的根因）。
	if envInt("MNEMO_COV_RERANK_IDF", 0) == 1 {
		df := map[string]int{}
		for _, sid := range sids {
			for t := range seen[sid] {
				df[t]++
			}
		}
		for _, sid := range sids {
			cov[sid] = idfCoverage(seen[sid], terms, df, len(sids))
		}
	}
	// 词频闸门已在上面（cov 计算后、SIZE_P/IDF 之前）应用，这里不再覆盖。
	// 第一名覆盖闸（`MNEMO_COV_RERANK_TOP1_MAX_COV`，默认 0 = 不设闸）：**只有当第一名自己
	// 覆盖不够**时才重排。
	//
	// 为什么这道闸比"头部最大覆盖"更准（2026-12-05）：en-80 是"英文关键词 × 中文会话"，
	// 被关键词命中的第一名覆盖率通常已经不低（词就在它里面），此时按覆盖重排等于拿
	// "谁重复得更多"当相关度 —— 实测 hit@1 43→38。而 LoCoMo cat1 的第一名多半是向量挑的、
	// 只沾到问句的一部分词，覆盖低，正是该重排的地带。
	if tc := envFloat("MNEMO_COV_RERANK_TOP1_MAX_COV", 0.65); tc > 0 {
		if cov[hits[0].SessionID] >= tc {
			return hits, nil
		}
	}
	// 覆盖信号闸（`MNEMO_COV_RERANK_MIN_COV`，默认 0 = 不设闸）：头部最大覆盖都低到
	// 没有区分度时不重排。用来区分"真的读过问句里的词"（LoCoMo cat1，英文问英文料）与
	// "词根本没出现在语料里、全靠语义/合成问连上"（en-80：英文关键词 × 中文会话）——
	// 后者的覆盖度全是噪声，按它重排就是在掷骰子（实测 hit@1 43→38）。
	if mc := envFloat("MNEMO_COV_RERANK_MIN_COV", 0); mc > 0 {
		best := 0.0
		for _, sid := range sids {
			if cov[sid] > best {
				best = cov[sid]
			}
		}
		if best < mc {
			return hits, nil
		}
	}
	// 覆盖增益闸（`MNEMO_COV_RERANK_MIN_GAIN`，默认 0 = 不设闸）。
	//
	// 为什么需要（2026-12-05）：把 WEAK_ONLY 关掉能让 LoCoMo cat1（282 题多跳）hit@1 77→**102**，
	// 但本地 en-80 掉 5 条（43→38）—— 那边是"重复了问句的词、但并不是答案"的会话被顶上来了。
	// 两者的区别不在"有没有更高的覆盖"，而在**增益有多大**：多跳题的真值覆盖明显高于第一名，
	// 而 en-80 的竞争只是噪声级差异。所以只在"头部最佳覆盖比当前第一名高出 ≥ 这个量"时才重排。
	if gain := envFloat("MNEMO_COV_RERANK_MIN_GAIN", 0); gain > 0 {
		c0 := cov[hits[0].SessionID]
		best := c0
		for _, sid := range sids {
			if cov[sid] > best {
				best = cov[sid]
			}
		}
		if best-c0 < gain {
			return hits, nil
		}
	}
	head := make([]Hit, top)
	copy(head, hits[:top])
	// 排序键 = 原分 × (1 - w + w·覆盖)：纯覆盖会伤"答案不复述问句"的会话
	// （本机英文集实测 3 题由对变错），掺回原分等于要求"覆盖高、且本来也不差"。
	w := envFloat("MNEMO_COV_RERANK_W", 1.0)
	if w < 0 {
		w = 0
	}
	if w > 1 {
		w = 1
	}
	key := func(h Hit) float64 { return h.Score * (1 - w + w*cov[h.SessionID]) }
	// 家族通道补进来的条目**钉住槽位**（2026-12-08 审查 B3）。
	//
	// 为什么必须钉：族员的覆盖度按定义是 0（查询根本没命中它们，是父子边把它们带来的），
	// w=1 时 key 恒为 0 —— 头部只要有一条覆盖命中，整族就被压到窗口末尾，
	// "提到第 3 名起"在有条目覆盖的查询上根本不成立。族员的位置来自**结构**（同族已进候选），
	// 不来自覆盖，所以它不该参与覆盖重排：只把非族员按覆盖排序，族员留在原位。
	pinned := make(map[int]bool, len(head))
	var rest []Hit
	for i, h := range head {
		if hasLane(h, "family_expand") {
			pinned[i] = true
			continue
		}
		rest = append(rest, h)
	}
	stableSort(rest, func(a, b Hit) bool { return key(a) > key(b) })
	for i := range head {
		if pinned[i] {
			continue
		}
		head[i] = rest[0]
		rest = rest[1:]
	}
	out := make([]Hit, 0, len(hits))
	out = append(out, head...)
	out = append(out, hits[top:]...)
	return out, nil
}

// hasLane 这条命中是否来自某条通道（Lanes 是通道名列表）。
func hasLane(h Hit, name string) bool {
	for _, l := range h.Lanes {
		if l == name {
			return true
		}
	}
	return false
}

// stableSort 插入排序（头部最多 20 条，插入排序比 sort.SliceStable 的接口开销小且天然稳定）。
func stableSort(hits []Hit, less func(a, b Hit) bool) {
	for i := 1; i < len(hits); i++ {
		for j := i; j > 0 && less(hits[j], hits[j-1]); j-- {
			hits[j], hits[j-1] = hits[j-1], hits[j]
		}
	}
}

// ContentTerms 导出 contentTerms：给 `bench eval --diagnose` 这类离线工具复用
// 「查询里哪些词算实词」的同一套口径（别在 cmd 里再写一份，否则归因和闸门会对不上）。
func ContentTerms(norm string) []string { return contentTerms(norm) }

// Coverage 会话级实词覆盖率（0~1）。给离线归因用：覆盖 ≥0.5 却没进候选池，
// 说明不是"词面不匹配"，而是被某道闸门/候选深度丢了 —— 这两种漏召的修法完全不同。
func (r *Recaller) Coverage(ctx context.Context, norm string, sids []string) (map[string]float64, error) {
	return r.sessionCoverage(ctx, contentTerms(norm), sids, nil)
}

// hasExactLane 这条命中是否有精确词法支撑（fts / cjk / trgm / 事件级精确串）。
//
// 用作覆盖重排的闸门：有精确支撑 = "这句话里真的出现了这些词"，此时按覆盖度重排
// 会把"答案不复述问句"的会话挤掉（en-80 的老结论）；没有精确支撑 = 只是在语义上相关，
// 那正是覆盖度该说话的地带。
func hasExactLane(h Hit) bool {
	for _, l := range h.Lanes {
		switch l {
		case "fts", "cjk", "trgm":
			return true
		}
	}
	return false
}

// medianInt 中位数（空切片返回 0）。只在头部窗口上算，不做全库统计。
func medianInt(xs []int) int {
	if len(xs) == 0 {
		return 0
	}
	cp := append([]int(nil), xs...)
	sort.Ints(cp)
	return cp[len(cp)/2]
}
