package retrieve

import (
	"fmt"
	"sort"
	"strings"
)

// 「家族通道」（**默认开**，`MNEMO_FAMILY_EXPAND=0` 可完全回滚）：命中一个会话时，把与它同族（父 / 子 / 兄弟，各一跳）的会话
// 整块提到头部。
//
// 为什么需要它（2026-12-07 实测，见 bench/golden/wf-multihop.jsonl）：wf 工作流的子会话
// （各路审查/复核）在库里是独立会话，只有 `sessions.parent_id` 这条边把它们绑回父会话。
// 12 道「这次 wf.dev-review 的各路审查结论分别落在哪几次会话里」的真值跨 parent/child，
// 而检索**不沿父子边扩**：41 个真值会话里 19 个能进前 60、只有 4 个进前 8，
// **父会话一次都没进过前 60** —— 父会话只留了"调用一次 subagent 工具"这类派活记录，
// 词法上匹配不上要问的东西，而答案压在它下面那几条子会话里。
//
// 所以这条通道补的不是"多召回一点"，而是一条结构信息：同族会话是同一次任务的不同分工，
// 族里只要有一条进了候选，这一族就是这次任务的完整切片。**必须是整块提升**，
// 只补"没进候选的那几条"是不够的 —— 2026-12-07 第一版就是这么写的，族里排在第 30 名的
// 那条原地不动，R@8 只从 0.13 抬到 0.24。
//
// 与页通道（pageexpand.go）同构：只动名额、不改候选池的生成与排序依据。
// 差别在触发条件 —— 页靠查询词命中页的 question+keywords，家族靠"这一族里有一条进了候选"。
//
// 默认开（2026-12-08 定稿口径）。**现值按默认参数（含 `MNEMO_FAMILY_SKIP_SOURCES=pi`）**：
// wf-multihop hit@1/3/8 0/0/4 · R@8 0.28（接通道前是 0/0/0 · R@8 0.10），代价是
// multi-pages hit@1 8→7（R@8 0.59→0.58），其余六套逐位不动 —— 没有父子边的语料上这条
// 通道结构上不可能开火。12-07 那批 0.13→0.43 是**未加来源过滤**时的读数，已不可复现
// （见 docs/实测与基线.md 多跳集一节）。
// 数字与三档参数对照见 docs/环境变量.md §八·补4.5；任何一次语料变动后都要先用八套集回归。

// familyExpandDecay 家族会员借"族里名次最高那条"的分数时的折扣。
//
// 0.9 与页通道同一取值：它们都是"自己没有分，借同一条证据链上那条的分"。
// 再低会被排到弱命中之后，失去"补名额"的意义；高于 1 会顶掉真有分的命中。
const familyExpandDecay = 0.9

// candRow 候选行（会话 id + 名次分 + 最近命中时间）。
//
// 放在包级而不是 recall 里的局部类型：家族通道要按家族整块重排这行切片
// （familyexpand.go），局部类型在别的文件里引用不到。
type candRow struct {
	sid    string
	score  float64
	bestTS int64
}

func familyExpandOn() bool {
	return envInt("MNEMO_FAMILY_EXPAND", 1) != 0
}

// familySkipSources 家族通道要挡在外面的来源里的**派活子会话**（默认 pi，逗号分隔）。
//
// 为什么（2026-12-08 实测，见 docs/实测与基线.md 多跳集一节）：pi 的派活子会话
// （wf 调 subagent 做「兜底裁决」那一类）与父会话长得很像 —— 标题几乎逐字重复、
// 又都在同一次任务里 —— 于是它们互相凑够 MIN_IN、整块提到第 3 名起，把真值挤出去。
// 把 pi 挡在家族外（不当种子、也不当补位）之后，同一份快照上 wf-multihop
// R@8 0.08 → 0.28、hit@8 1 → 5；关掉整条通道只有 0.10 —— 所以不是通道多余，
// 是「同一任务里的另一把尺」不该被当成同一份证据。
func familySkipSources() map[string]struct{} {
	out := map[string]struct{}{}
	for _, s := range strings.Split(envStr("MNEMO_FAMILY_SKIP_SOURCES", "pi"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			out[s] = struct{}{}
		}
	}
	return out
}

// dropSkipSources 把来源在 skip 里的会话从 ids 里剔掉（skip 为空时原样返回）。
func (r *Recaller) dropSkipSources(ids []string, skip map[string]struct{}) []string {
	if len(skip) == 0 || len(ids) == 0 {
		return ids
	}
	org, err := r.db.SessionOrigins(ids)
	if err != nil {
		return nil // 读不到来源就当"一条都不可用"：宁可这条通道不开火，也别把另一把尺当成证据
	}
	// 只挡**派活子会话**（有父边的那一层）：同样是 pi 的顶层会话不算，顶层会话自己带着
	// 一族子代理时，"整族提前"仍然成立。实测（2026-12-08，活库快照）：挡掉 pi 的
	// 派活子会话，wf-multihop R@8 0.08→0.28、hit@8 1→5；代价是 multi-pages hit@1 8→7
	// （那套集的收益本来就来自 pi 族的整块提升，只有 1 条）。
	out := ids[:0]
	for _, id := range ids {
		o := org[id]
		if _, bad := skip[o.Source]; bad && o.Parent != "" {
			continue
		}
		out = append(out, id)
	}
	return out
}

// summarySessions 这些候选里哪些会话带压缩摘要事件（kind='summary'）。
//
// 一条 SQL 拿全（走 session_id 索引；没有摘要事件的库零成本返回空）。读不到就当没摘要 ——
// 退到 Week1 行为，绝不把召回打挂。
func (r *Recaller) summarySessions(ids []string) map[string]struct{} {
	out := map[string]struct{}{}
	if r.db == nil || r.db.R() == nil || len(ids) == 0 {
		return out
	}
	q := fmt.Sprintf(`SELECT DISTINCT session_id FROM events WHERE kind = 'summary' AND session_id IN (%s)`,
		placeholders(len(ids)))
	rows, err := r.db.R().Query(q, toAnyStrings(ids)...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return map[string]struct{}{}
		}
		out[sid] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		// 读错当「没摘要」（同上面的错误口径）：绝不把半截摘要集合当真集合用。
		return map[string]struct{}{}
	}
	return out
}

// familySummaryFold 同族 summary 排前 + 原文折叠计数（P1，2026-12-31）。
//
// 背景：P0 起压缩摘要以 kind='summary' 事件入库（与原文同一个会话/同一族）；同一次查询
// 可能既命中摘要又命中原文（同族双命中）。P1 口径：
//   - 同族里带摘要的会话占该族的名次槽（**摘要排前**，首选片段）；
//   - 同一族只出一条（摘要那条），其余同族命中**折叠**进计数 st.Cands["family_summary_fold"]；
//   - 旋钮：挂家族通道的 `MNEMO_FAMILY_EXPAND=0`（整条家族通道关即回 Week1 行为；不另开新旋钮——
//     新 env 旋钮要同步注册表/env 文档，而 P1 的回滚口径就是"挂 familyexpand 旋钮"）。
//
// 只改名次与条数（同 familyexpand 的纪律：不改候选池的生成与打分依据）。
func (r *Recaller) familySummaryFold(rows []candRow, st *Stats) []candRow {
	if !familyExpandOn() || len(rows) < 2 {
		return rows
	}
	ids := make([]string, 0, len(rows))
	for _, rr := range rows {
		if !isPseudoID(rr.sid) {
			ids = append(ids, rr.sid)
		}
	}
	sum := r.summarySessions(ids)
	if len(sum) == 0 {
		return rows // 库里（候选里）没有摘要：直接回原样
	}
	fam, err := r.db.SessionFamilyOf(ids)
	if err != nil || len(fam) == 0 {
		return rows
	}
	// 家族键：{自己 ∪ 同族成员} 里字典序最小的 id（同族任一成员算出来的键相同）。
	famKey := func(id string) string {
		k := id
		for _, m := range fam[id] {
			if m < k {
				k = m
			}
		}
		return k
	}
	groups := map[string][]int{}
	for i, rr := range rows {
		if isPseudoID(rr.sid) {
			continue
		}
		k := famKey(rr.sid)
		groups[k] = append(groups[k], i)
	}
	// 只处理「同族 ≥ 2 条命中 且 族里带摘要」的族：rows 已按名次排，第一条摘要会话即该族代表。
	rep := map[string]int{}
	dropCount := 0
	for k, idx := range groups {
		if len(idx) < 2 {
			continue
		}
		pick := -1
		for _, j := range idx {
			if _, ok := sum[rows[j].sid]; ok {
				pick = j
				break
			}
		}
		if pick < 0 {
			continue
		}
		rep[k] = pick
		dropCount += len(idx) - 1
	}
	if len(rep) == 0 {
		return rows
	}
	out := make([]candRow, 0, len(rows)-dropCount)
	emitted := map[string]struct{}{}
	for _, rr := range rows {
		if isPseudoID(rr.sid) {
			out = append(out, rr)
			continue
		}
		k := famKey(rr.sid)
		if pick, ok := rep[k]; ok {
			if _, seen := emitted[k]; seen {
				continue // 同族折叠：只出一条
			}
			emitted[k] = struct{}{}
			out = append(out, rows[pick]) // 摘要那条占该族的名次槽（排前）
			continue
		}
		out = append(out, rr)
	}
	if st != nil && st.Cands != nil {
		st.Cands["family_summary_fold"] = dropCount
	}
	return out
}

// familyExpandRows 把候选里的家族整块提到头部，返回（新行、家族会员的分数）。
//
// 入参是**排序后的候选行、还没截断到 Limit**：家族种子要能在 9~40 名里找到，
// 只在头部 8 条里找就永远补不进来。
//
// 族员的选择：从前 `SEEDS` 名命中出发，取每个族的**全部成员**（父 + 子 + 兄弟，上限 MAX），
// 只取第一个出现该族的那个种子的顺序（一族只提升一次，不让一族吃掉整张榜）。
func (r *Recaller) familyExpandRows(rows []candRow, st *Stats) ([]candRow, map[string]float64) {
	out, fam := r.familyExpandRowsRaw(rows, st)
	// P1：同族 summary 排前 + 原文折叠计数（`MNEMO_FAMILY_EXPAND=0` 关 → 原样返回）。
	return r.familySummaryFold(out, st), fam
}

func (r *Recaller) familyExpandRowsRaw(rows []candRow, st *Stats) ([]candRow, map[string]float64) {
	if !familyExpandOn() || len(rows) == 0 {
		return rows, nil
	}
	maxPer := envInt("MNEMO_FAMILY_EXPAND_MAX", 6)
	if maxPer <= 0 {
		return rows, nil
	}
	// 结构证据门槛（2026-12-07 调出来的）：族里至少有几条**自己就进了候选**。
	// 取 1 或 2 = 命中一两条就提升整族，实测把 multi-pages 的正确成员挤出前 8
	// （min_in=1：R@8 0.58→0.48、hit@1 7→5；min_in=2：hit@1 7→6、hit@3 10→9）。
	// 取 3 之后 multi-pages 与另外六套逐位不动，而 wf-multihop 的 R@8 仍是 0.43。
	minIn := envInt("MNEMO_FAMILY_EXPAND_MIN_IN", 3)
	if minIn < 1 {
		minIn = 1
	}
	seeds := envInt("MNEMO_FAMILY_EXPAND_SEEDS", 20)
	// 下限也要护住（2026-12-08 审查）：以前只 clamp 上界，`SEEDS=-1` 会让 rows[:-1] panic，
	// `KEEP=-1` 会让后面 rest[:at] panic —— 一个手滑的环境变量能把 MCP 进程带崩。
	if seeds < 0 {
		seeds = 0
	}
	if seeds > len(rows) {
		seeds = len(rows)
	}
	keep := envInt("MNEMO_FAMILY_EXPAND_KEEP", 2)
	if keep < 0 {
		keep = 0
	}
	if keep > len(rows) {
		keep = len(rows)
	}
	var seedIDs []string
	for _, rr := range rows[:seeds] {
		if isPseudoID(rr.sid) {
			continue // 笔记/页/文档没有 sessions 行，也就没有父子边
		}
		seedIDs = append(seedIDs, rr.sid)
	}
	if len(seedIDs) == 0 {
		return rows, nil
	}
	skip := familySkipSources()
	seedIDs = r.dropSkipSources(seedIDs, skip)
	if len(seedIDs) == 0 {
		return rows, nil
	}
	fam, err := r.db.SessionFamilyOf(seedIDs)
	if err != nil || len(fam) == 0 {
		return rows, nil
	}
	// 族员同样过滤：一个 wf 家族的族员里可能夹着 pi 派活子会话（它们挂在同一个父会话下）
	if len(skip) > 0 {
		var memberIDs []string
		for _, ms := range fam {
			memberIDs = append(memberIDs, ms...)
		}
		kept := r.dropSkipSources(memberIDs, skip)
		ok := make(map[string]struct{}, len(kept))
		for _, id := range kept {
			ok[id] = struct{}{}
		}
		for seed, ms := range fam {
			fresh := ms[:0]
			for _, id := range ms {
				if _, good := ok[id]; good {
					fresh = append(fresh, id)
				}
			}
			if len(fresh) == 0 {
				delete(fam, seed)
				continue
			}
			fam[seed] = fresh
		}
		if len(fam) == 0 {
			return rows, nil
		}
	}
	rank := make(map[string]int, len(rows))
	for i, rr := range rows {
		rank[rr.sid] = i
	}
	promoted := make(map[string]struct{}, len(rows))
	var blocks [][]string // 每个族一块，块内按原名次排
	for _, sid := range seedIDs {
		members := fam[sid]
		if len(members) == 0 {
			continue
		}
		// 一族的成员：种子自己 + 它的父/子/兄弟（父就是"家族根"，族员里已包含它）
		block := append([]string{sid}, members...)
		nIn := 0
		for _, m := range block {
			if _, ok := rank[m]; ok {
				nIn++
			}
		}
		if nIn < minIn {
			continue // 族里只有这一条自己在候选里：结构证据不足，不当成一条答案切片
		}
		// 排掉已经在前 keep 名里的（那几条的位置比家族聚合更硬，不动）
		var fresh []string
		dup := false
		for _, m := range block {
			if i, ok := rank[m]; ok && i < keep {
				continue
			}
			if _, ok := promoted[m]; ok {
				dup = true // 这一族已经被别的种子提升过
				break
			}
			fresh = append(fresh, m)
		}
		if dup || len(fresh) == 0 {
			continue
		}
		// 块内按**原名次**排（2026-12-08 审查）：members 来自 SessionFamilyOf 的
		// `ORDER BY started_at ASC`，不排序的话 fresh[:maxPer] 留下的是"最早开始的 6 条"，
		// 名次最好的族员反而被截掉（块占 3~8 名时正好掉出 @8）。不在候选里的排最后。
		pos := func(sid string) int {
			if i, ok := rank[sid]; ok {
				return i
			}
			return len(rows) + 1
		}
		sort.SliceStable(fresh, func(a, b int) bool { return pos(fresh[a]) < pos(fresh[b]) })
		if len(fresh) > maxPer {
			fresh = fresh[:maxPer]
		}
		for _, m := range fresh {
			promoted[m] = struct{}{}
		}
		blocks = append(blocks, fresh)
	}
	if len(blocks) == 0 {
		return rows, nil
	}
	drop := func(i int) bool {
		_, ok := promoted[rows[i].sid]
		return ok
	}
	// 借分：每个族用族里名次最高那条的分打折（那条可能就在被提升的块里）
	famScore := make(map[string]float64, len(promoted))
	base := 0.0
	for i := range rows {
		if i >= keep {
			base = rows[i].score * familyExpandDecay
			break
		}
	}
	var ins []candRow
	for _, block := range blocks {
		// 每族借**同一份**分：族里名次最高那条 × 折扣（2026-12-08 审查）。
		// 以前块内两种来源混用 —— 在候选里的用「自身分×0.9」、不在候选里的用千分之一的 base，
		// 同一块里量纲差几个数量级，Hit.Score 与名次自相矛盾（retrieve.go 那段
		// 「名次与分数必须同源」的纪律这里没照办）。
		top := 0.0
		for _, sid := range block {
			if i, ok := rank[sid]; ok && rows[i].score > top {
				top = rows[i].score
			}
		}
		if top <= 0 {
			top = base / familyExpandDecay // 整块都不在候选里：退回插入点的分
		}
		sc := top * familyExpandDecay
		for _, sid := range block {
			famScore[sid] = sc
			ins = append(ins, candRow{sid: sid, score: sc})
		}
	}
	rest := make([]candRow, 0, len(rows))
	for i := range rows {
		if drop(i) {
			continue
		}
		rest = append(rest, rows[i])
	}
	at := keep
	if at > len(rest) {
		at = len(rest)
	}
	out := make([]candRow, 0, len(rest)+len(ins))
	out = append(out, rest[:at]...)
	out = append(out, ins...)
	out = append(out, rest[at:]...)
	st.Cands["family_expand"] = len(ins)
	return out, famScore
}
