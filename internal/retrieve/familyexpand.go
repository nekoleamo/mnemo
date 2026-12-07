package retrieve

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
// 默认开（2026-12-07 实测后定的）：八套召回集里只有 wf-multihop 变（R@8 0.13→0.43、
// hit@3 1→3），另七套逐位不动 —— 没有父子边的语料上这条通道结构上不可能开火。
// 数字与三档参数对照见 docs/环境变量.md §八·补5；任何一次语料变动后都要先用八套集回归。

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

// familyExpandRows 把候选里的家族整块提到头部，返回（新行、家族会员的分数）。
//
// 入参是**排序后的候选行、还没截断到 Limit**：家族种子要能在 9~40 名里找到，
// 只在头部 8 条里找就永远补不进来。
//
// 族员的选择：从前 `SEEDS` 名命中出发，取每个族的**全部成员**（父 + 子 + 兄弟，上限 MAX），
// 只取第一个出现该族的那个种子的顺序（一族只提升一次，不让一族吃掉整张榜）。
func (r *Recaller) familyExpandRows(rows []candRow, st *Stats) ([]candRow, map[string]float64) {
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
	if seeds > len(rows) {
		seeds = len(rows)
	}
	keep := envInt("MNEMO_FAMILY_EXPAND_KEEP", 2)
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
	fam, err := r.db.SessionFamilyOf(seedIDs)
	if err != nil || len(fam) == 0 {
		return rows, nil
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
		for _, sid := range block {
			sc := base
			if i, ok := rank[sid]; ok && rows[i].score > 0 {
				sc = rows[i].score * familyExpandDecay
			}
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
