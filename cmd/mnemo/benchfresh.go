package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
)

// benchFreshCheck 体检里的「评测成绩是否还对得上现状」。
//
// 为什么需要（P1 第 9 项）：全量评测集的数字长期只活在 docs/bench-*.md 里，而库会被重建、
// 通道会被删、权重会被改 —— 文档还留着旧数字，后来人拿它当"现状"。落库之后可以直说：
// 「最近一次是 3 天前跑的，那时 470 个会话，现在 482 个（+2.6%）」。
//
// 三条判定（与信噪比有关，不是拍脑袋）：
//   - 没有成绩：info（不算问题 —— 大多数人没跑过评测）
//   - 会话数变化 > gap：warn（语料变了，旧分数不再代表现状）
//   - 超过 stale：warn（权重/通道改动不一定伴随会话数变化）
func benchFreshCheck(out io.Writer, warn, ok func(string, ...any),
	db *store.DB, total int, gap float64, stale time.Duration) {
	scores, err := benchScores(db)
	if err != nil || len(scores) == 0 {
		fmt.Fprintf(out, "· 评测成绩：库里没有落库记录（%s）\n", benchEvalHint())
		return
	}
	now := time.Now().UnixMilli()
	// v20：没有版本标记的行不可归因（不知道是哪个二进制跑的），只能作历史参考。
	// 用 · info 而不是 ⚠：这些行在库里的存在是**既成事实**，天天亮红灯只会让人关掉体检。
	var unattributed []string
	for _, sc := range scores {
		if sc.Tot.Version == "" {
			unattributed = append(unattributed, sc.Name())
		}
	}
	if len(unattributed) > 0 {
		fmt.Fprintf(out, "· 评测成绩 %d/%d 组没有版本标记（v20 之前跑的）：不可归因、不作地板 → %s\n",
			len(unattributed), len(scores), strings.Join(unattributed, " · "))
	}
	// 归一必须留痕（读路径把 base 行的 on-* 改成 off）：不说一句就是静默改写落库值。
	var normalized int
	for _, sc := range scores {
		if sc.Tot.RerankRaw != "" {
			normalized++
		}
	}
	if normalized > 0 {
		fmt.Fprintf(out, "· 评测成绩 %d/%d 行的重排口径按档位归一（盘上是 on-*，base 档零模型恒 off；原值见 bench baseline --json 的 rerank_state_raw）\n",
			normalized, len(scores))
	}
	// 另一代次行的标签走 benchGenIndex 归一化，与同一份输出里的 benchGenerationNote 同源：
	// 未归一的标签会和提示句里的代次自相矛盾（2026-12-29 审查 low）。
	ix := newBenchGenIndex(benchScoreRows(scores))
	for _, sc := range scores {
		// 跨代次（语料或 embedding 口径与当前活库对不上）不用会话数判 gap，
		// 但 age/retired 与语料无关照常判（2026-12-29 审查 high：整条跳过等于告警永不触发）。
		// 这一位由 benchScores 用活库算好，doctor 与 /trend 拿到的都是同一份判定。
		cross := sc.cross
		score := sc.Line()
		// 「另一代次」的口径只在 Stale 的 note 里写一处（/trend 直接用同一条 note）；
		// 这里只多补一句代次标签（快照/模型），不再自己造一份跨代次的措辞。
		level, note := sc.Stale(total, gap, stale, now)
		switch level {
		case "gap":
			warn("评测成绩可能过期：%s —— %s", score, note)
		case "age":
			if cross {
				_, label := ix.gen(sc.Tot)
				warn("评测成绩过期（%s）：%s —— %s", label, score, note)
			} else {
				warn("评测成绩过期：%s —— %s", score, note)
			}
		case "retired":
			fmt.Fprintf(out, "· 评测成绩：%s —— %s\n", score, note)
		default:
			if cross {
				_, label := ix.gen(sc.Tot)
				fmt.Fprintf(out, "· 评测成绩（%s）：%s（%s）\n", label, score, note)
			} else {
				ok("评测成绩：%s（%s）", score, note)
			}
		}
	}
}

// benchScoreRows 摊平成 store 行（代次归一化需要原始行）。
func benchScoreRows(scores []benchScore) []store.BenchResult {
	rows := make([]store.BenchResult, 0, len(scores))
	for _, sc := range scores {
		rows = append(rows, sc.Tot)
	}
	return rows
}

// benchScore 一条「某套集 + 某档位」的最新成绩（只看"合计"行，分类行是它的拆分）。
//
// 为什么抽成类型而不是直接写在 benchFreshCheck 里：界面（/trend）要显示同一批判定，
// 口径分两处写就迟早出现"体检说过期、页面上还是绿的"。
type benchScore struct {
	Set        string            `json:"set"`
	Tier       string            `json:"tier"`
	Tot        store.BenchResult `json:"total"`
	CreatedAt  int64             `json:"created_at"`
	SessionsAt int               `json:"sessions_at"`
	// Retired 这套集已经退出评测口径（不在同目录的 eval-sets.txt 白名单里）。
	//
	// 为什么要这一位（2026-12-05）：成绩行留在 bench_results 里，而"哪几套集算数"的知识
	// 只写在 bench/golden/eval-sets.txt —— 两处一失联，体检就天天拿一套已停用集的旧分数报警
	// （queries-v2：30 条里 27 条真值不唯一，2026-11-29 起退出分母）。历史成绩不删（趋势要它），
	// 只是不再参与"过期与否"的判定。
	Retired bool `json:"retired,omitempty"`
	// cross 这条成绩是不是「另一代次」（语料或 embedding 口径与当前活库对不上）。
	//
	// 为什么存在结构上而不是当参数传（2026-12-29 审查 medium）：以前 Stale 把 cross 写死
	// false、另开一个 staleOf(cross, …) 给体检用，于是同一行成绩在 doctor 说「不跨代比」、
	// 在 /trend 却被会话数判成「语料已变 / 太旧」—— 两个入口两套口径。现在
	// benchScores 建行时就用活库算好这一位，判定只走 Stale 一个入口（零值 = 无活库上下文的
	// 零散构造，按老口径照常比）。
	cross bool
}

// SameCorpus 这条成绩的语料与本活库同不同源（同源才拿会话数比涨跌）。
//
// 2026-12-29 审查 high：以前「snapshot 路径 != db.Path()」一律判跨代 —— 而 `bench auto`
// （文档标准流程）永远在冻结快照 weekly-snap/bench-auto-*.db 上跑、promote 回来原样保留该路径，
// 于是活库成绩行恒跨代，体检的 gap/age/retired 判定整条失效。判定改成看**血统**：
//   - db_snapshot 为空 = v20 之前或 promote 搬运的不可归因行，无从判定代次 → 按老口径照常比；
//   - db_snapshot 就是本活库 → 同源；
//   - db_snapshot 带冻结名片、名片 From 就是本活库 → 同源（冻结快照是本活库某一时刻的副本，
//     之后会话涨了正是 gap 要报的）；
//   - 其余（另一份库 / 固定 corpus / 名片没了）→ 另一代语料，不拿会话数比。
func (b benchScore) SameCorpus(db *store.DB) bool {
	if b.Tot.Snapshot == "" || sameFile(b.Tot.Snapshot, db.Path()) {
		return true
	}
	if m, ok := readSnapshotMarker(b.Tot.Snapshot); ok && m.From != "" {
		return cleanAbs(m.From) == cleanAbs(db.Path()) || sameFile(m.From, db.Path())
	}
	return false
}

// CrossGeneration 这条成绩是不是「另一代次」（语料或 embedding 口径与当前活库对不上）。
//
// 语料同不同源交给 SameCorpus（快照路径不同 ≠ 另一代语料）；模型侧：
//   - embed_model 为空 = base 档不调模型或没记（不是换了模型）→ 不算换代；
//   - 行里记了模型且与当前配置模型不同 → 另一代次。
func (b benchScore) CrossGeneration(db *store.DB, liveModel string) bool {
	if !b.SameCorpus(db) {
		return true
	}
	return b.Tot.EmbedModel != "" && liveModel != "" && b.Tot.EmbedModel != liveModel
}

// Name 显示名：needles-950.jsonl[pro]（集合名取 basename，现场跑临时集也能看懂）。
func (b benchScore) Name() string {
	n := filepath.Base(b.Set)
	if b.Tier != "" {
		n += "[" + b.Tier + "]"
	}
	return n
}

// Line 一行成绩的紧凑写法：needles-950.jsonl[base] 655/660/660（n=707, 11/51 ms）。
func (b benchScore) Line() string {
	s := fmt.Sprintf("%s %d/%d/%d（n=%d, %d/%d ms）", b.Name(),
		b.Tot.Hit1, b.Tot.Hit3, b.Tot.Hit8, b.Tot.N, b.Tot.P50MS, b.Tot.P95MS)
	// R@8 只对多证据集存在（单真值集上它恒等于 hit@8，报了只会稀释信号）
	if b.Tot.R8Set {
		s = fmt.Sprintf("%s %d/%d/%d R@8 %.2f（n=%d, %d/%d ms）", b.Name(),
			b.Tot.Hit1, b.Tot.Hit3, b.Tot.Hit8, b.Tot.R8, b.Tot.N, b.Tot.P50MS, b.Tot.P95MS)
	}
	// project 口径：空串 = 旧 bench 口径（Project=""），非空 = 线上同源（cwd 的目录名）。
	// 笔记类集在两个口径下差 2 条，所以成绩后面必须带上它，否则前后两次没法比。
	if b.Tot.Project != "" {
		s += " · project=" + b.Tot.Project
	}
	// v20：版本是"这分数还算不算数"的第一判据，有就一定要打出来。
	if b.Tot.Version != "" {
		s += " · " + b.Tot.Version
	}
	// v23：重排口径（纪律③）—— 空串是 v23 之前的旧行，不能倒推开/关；
	// 降级>0 说明服务忙过，整批数字不可归因（2026-12-01 paraphrase 23→20 就是这么来的）。
	if b.Tot.Rerank != "" {
		s += " · 重排 " + b.Tot.Rerank
	}
	if b.Tot.RerankDegraded > 0 {
		s += fmt.Sprintf("（降级 %d 次，数不可归因）", b.Tot.RerankDegraded)
	}
	// 读路径会把与档位矛盾的口径归一（base 恒 off）。归一不说原值 = 静默改写。
	if b.Tot.RerankRaw != "" {
		s += fmt.Sprintf("（盘上 %s，已按 base 档归一）", b.Tot.RerankRaw)
	}
	// 文档集的 hit@k 是「真值文件出现在前 k」，不是会话命中 —— 同一个词两种指标，
	// 不标出来就会有人拿 doc-30 的 11/18/25 跟 needles 的 647/652/655 比。
	if b.Tot.Kind == benchSetDoc {
		s += " · doc 集（真值=文件，hit@k 不是会话命中）"
	}
	return s
}

// Stale 这条成绩"还代表不代表现状"（唯一入口：doctor 与 /trend 都走这里）。
// 跨代次的成绩（b.cross，由 benchScores 算好）跳过语料 gap，但 age/retired 与语料无关照常判。
// 返回等级与人话：
//
//	"gap" —— 语料变了（会话数涨超 gap），旧分数不再代表现状。**只对会话集**：
//	         doc 集的语料是文档索引（文件/段），与会话数无关（2026-12-09 审查）
//	"age" —— 太旧了（权重/通道改动不一定伴随会话数变化）
//	""    —— 还行，返回一句"X 前跑的，当时 N 个会话"（doc 集不提会话数）
//
// 两个阈值都由调用方给（doctor 的 derivedGap / derivedStaleHours），
// 这样界面和体检用的是同一套数字，不用在两处各写一遍。
func (b benchScore) Stale(total int, gap float64, staleFor time.Duration, now int64) (string, string) {
	if b.Retired {
		// 已停用的集不谈过期：它的分数本来就不参与分母，报警只会让人天天去关体检。
		return "retired", "已停用（不在 eval-sets.txt 白名单里），成绩只作历史参考"
	}
	age := time.Duration(now-b.CreatedAt) * time.Millisecond
	// 提示里的重跑命令必须与集种类同源（2026-12-09 审查）：doc 集用会话读取器（`bench eval`）
	// 跑只会得到 0 条并 exit 0 —— 正好是 benchkind.go 里写明要避免的静默空成绩。
	hint := benchEvalHint()
	if b.Tot.Kind == benchSetDoc {
		hint = benchDocHint()
	}
	// 会话数涨了不等于文档集过期：doc-30 的语料是文档索引，拿 SessionsAt 判只会给出假过期。
	// （文档层的计数没在成绩行里存，所以 doc 集这一版只看 age 档。）
	if !b.cross && b.Tot.Kind != benchSetDoc && total > 0 && b.SessionsAt > 0 {
		pct := float64(total-b.SessionsAt) / float64(b.SessionsAt) * 100
		if pct/100 > gap {
			return "gap", fmt.Sprintf("跑的时候 %d 个会话，现在 %d 个（%+.1f%%），重跑：%s",
				b.SessionsAt, total, pct, hint)
		}
	}
	if age > staleFor {
		if b.cross {
			return "age", fmt.Sprintf("%s前跑的（另一代次，不拿会话数比，只按年龄判），重跑：%s", humanAge(age), hint)
		}
		return "age", fmt.Sprintf("%s前跑的，重跑：%s", humanAge(age), hint)
	}
	// b.cross 的措辞必须写进 note：doctor 与 /trend 都显示这一句，
	// 只在一处加标签就会出现「体检说跨代、页面说可用」的分叉（2026-12-29 审查 medium）。
	if b.Tot.Kind == benchSetDoc {
		if b.cross {
			return "", fmt.Sprintf("%s前跑的（另一代次，不拿会话数比；文档集不看会话数）", humanAge(age))
		}
		return "", fmt.Sprintf("%s前跑的（文档集不看会话数）", humanAge(age))
	}
	if b.cross {
		return "", fmt.Sprintf("%s前跑的（另一代次，不拿会话数比）", humanAge(age))
	}
	return "", fmt.Sprintf("%s前跑的，当时 %d 个会话", humanAge(age), b.SessionsAt)
}

// benchScores 按 set + 档位聚合最新成绩（每组只取"合计"行，顺序跟着 LatestBenchResults）。
//
// 为什么要按档位分：同一套集可以有 base 与 pro 两份成绩（两档各跑一次），
// 以前只按 set 聚合 → 后写入的那份把另一份盖掉，体检里永远只看到一个档位。
func benchScores(db *store.DB) ([]benchScore, error) {
	res, err := db.LatestBenchResults()
	if err != nil {
		return nil, err
	}
	// 只认默认 mode（空串）：实验口径（`--exclude-since` 的 mode=since-<日期>、
	// `bench eval --mode fix --save`）不是现值。不筛的话，一旦这类行被 --promote
	// 搬进活库，它的「合计」行会按 set+tier 与地板行共用一组，体检把实验值报成现状
	//（2026-12-12 审查 medium；文档表早就只认默认 mode，这里对齐）。
	// **先筛再建归一化索引**：实验行的 embed_model 不该污染默认行的代次归一
	//（2026-12-29 审查 medium）。
	rows := make([]store.BenchResult, 0, len(res))
	for _, r := range res {
		if r.Mode == "" {
			rows = append(rows, r)
		}
	}
	ix := newBenchGenIndex(rows)
	idx := map[string]int{}
	var out []benchScore
	for _, r := range rows {
		// 分组键带代次（经 benchGenIndex 归一化，base 行的空 embed_model 不另算一代）：
		// 同一套集同一档位跨代次的两行不互相顶掉，体检/趋势各报各的（不跨代比）。
		genKey, _ := ix.gen(r)
		k := r.Set + "\x00" + r.Tier + "\x00" + genKey
		i, seen := idx[k]
		if !seen {
			i = len(out)
			idx[k] = i
			out = append(out, benchScore{Set: r.Set, Tier: r.Tier})
		}
		b := &out[i]
		if isTotalKind(r.Kind) { // 文档集的合计行 kind='doc'（见 isTotalKind）
			b.Tot = r
		}
		if r.CreatedAt > b.CreatedAt {
			b.CreatedAt = r.CreatedAt
		}
		if r.SessionsAt > 0 {
			b.SessionsAt = r.SessionsAt
		}
	}
	// 标出"已停用"的集：白名单在 set_path 同目录（不依赖 cwd，doctor 与 /trend 走同一处）
	if len(out) > 0 {
		manifest, known := evalManifestSets(filepath.Dir(out[0].Tot.Set))
		if known {
			for i := range out {
				out[i].Retired = !manifest[setBaseName(out[i].Tot.Set)]
			}
		}
	}
	// 没有"合计"行的组（写库时被打断）不显示：一个没有合计的成绩只会让人误读
	kept := out[:0]
	for _, b := range out {
		if b.Tot.N > 0 {
			kept = append(kept, b)
		}
	}
	// 代次关系统一在这里算（全仓唯一一处）：活库模型与语料血统都齐了，
	// 复查调用方（doctor 的 benchFreshCheck、界面 /trend）只读这一位，不再各算一次。
	liveModel := retrieve.ResolveEmbed(db).Model
	for i := range kept {
		kept[i].cross = kept[i].CrossGeneration(db, liveModel)
	}
	return kept, nil
}

// injectFreshCheck 体检里的「注入质量有没有在变差」。
//
// 为什么要单独一条（§P1）：注入是每轮都付的成本，但它的质量长期零测量 ——
// 召回有 needles/复述/评委分，注入连一个数都没有，改卡摘要/笔记优先/字节裁剪全靠手感。
// 现在 bench inject --save 会落一条快照，这里报「现在多少 + 比同套集上次好还是差」。
//
// 判定（只在**同一套集**之间比，换集不谈趋势）：
//   - 没记录：info（不算问题，大多数人没跑过）
//   - 事实命中率比上次低 ≥ 5 个百分点：warn（注入变差了，最值得抓的回归）
//   - 会话命中率掉了：warn（期望会话根本没进注入块）
func injectFreshCheck(out io.Writer, warn, ok func(string, ...any), db *store.DB) {
	hist, err := db.InjectHistory()
	if err != nil || len(hist) == 0 {
		fmt.Fprintf(out, "· 注入基线：库里没有记录（跑一次 mnemo bench inject --save 就能被体检对上）\n")
		return
	}
	// **每套集×档位各报一行**（最新那次）：周跑会同时写 base/pro（数值差很远，混着比就是假趋势），
	// 只报"最后一条"还会让另一套在体检里彻底消失（而它恰恰是趋势断点）。
	keyOf := func(r store.InjectRecord) string {
		k := r.Set
		if r.Tier != "" {
			k += "|" + r.Tier
		}
		return k
	}
	order := []string{}
	lastOf := map[string]int{}
	for i, r := range hist {
		k := keyOf(r)
		if _, seen := lastOf[k]; !seen {
			order = append(order, k)
		}
		lastOf[k] = i
	}
	for _, key := range order {
		i := lastOf[key]
		last := hist[i]
		name := filepath.Base(last.Set)
		if last.Tier != "" {
			name += "[" + last.Tier + "]"
		} else {
			name += "[档位未知]" // 单档时代的老记录：只报数，不拿来跟分档的新记录比
		}
		line := fmt.Sprintf("注入基线（%s）：会话命中 %s · 事实命中 %s · %.0f B / %.1f 条（%s前跑的）",
			name,
			countPct(last.SessionHit, last.SessionN), countPct(last.FactHit, last.FactN),
			float64(last.AvgBytes), last.AvgItems,
			humanAge(time.Duration(time.Now().UnixMilli()-last.CreatedAt)*time.Millisecond))
		if last.JudgeN > 0 || last.JudgeSkipped > 0 {
			// 语义口径单独一段（2026-12-07）：字面口径量的是逐字子串，卡摘要一改写就把
			// "模型其实读到了"记成漏。两个数并列，谁掉了看谁。
			// 全量漏回（JudgeN=0 但 JudgeSkipped>0）以前整段不打印，看起来像没配判官 ——
			// 限流把尺子弄丢了也要说出来（2026-12-08 审查 low）。
			if last.JudgeN > 0 {
				line += fmt.Sprintf(" · 语义判官 %s", countPct(last.JudgeHit, last.JudgeN))
			} else {
				line += " · 语义判官 0/0（判官没跑成）"
			}
			if last.JudgeSkipped > 0 {
				line += fmt.Sprintf("（判官漏回 %d 条，未计入分母）", last.JudgeSkipped)
			}
		}
		if last.Runs > 1 {
			line += fmt.Sprintf("（%d 次中位）", last.Runs)
		}
		var prev *store.InjectRecord
		for j := i - 1; j >= 0; j-- {
			// **只跟同档位比**：base 与 pro 的注入数值差一截（32/60 vs 43/60），
			// 混着比就是必报警的假趋势。档位未知的老记录也单独一组。
			if hist[j].Set != last.Set || hist[j].Tier != last.Tier {
				continue
			}
			prev = &hist[j]
			break
		}
		if prev == nil {
			ok("%s（首次记录，没有对比）", line)
			continue
		}
		// 分母变了就先说清口径：摘掉 label_issue、改评测集、换排除表之后，
		// "会话命中少 11 条"是分母变化，不是退化 —— 按条数比会天天报假警
		// （2026-11-28 清完口径第一次跑就撞上：needles 660 → 643，doctor 报"少 11 条"）。
		if prev.SessionN != last.SessionN || prev.FactN != last.FactN {
			ok("%s —— 分母变了（会话 %d→%d · 事实 %d→%d），比率 %s → %s（不可按条数比）",
				line, prev.SessionN, last.SessionN, prev.FactN, last.FactN,
				countPct(prev.SessionHit, prev.SessionN), countPct(last.SessionHit, last.SessionN))
			continue
		}
		// 预算变了同理：800 B 与 1200 B 里能装的条目数不同，命中数当然不同。
		// 老记录没有 budget 字段（0）= 当年那个 800 B 的口径。
		if b1, b2 := budgetOf(*prev), budgetOf(last); b1 != b2 {
			ok("%s —— 预算口径变了（%d→%d B），比率 %s → %s（不可按条数比）",
				line, b1, b2, countPct(prev.SessionHit, prev.SessionN), countPct(last.SessionHit, last.SessionN))
			continue
		}
		// 噪声带宽（§68）：这套度量本身会抖 —— pro 档走向量路，向量超时（默认 300 ms）会让
		// 个别查询静默降级，同一份库同一份代码实测 43/60 与 41/60 都出现过。
		// 所以单条差异不当回归：两个指标都按**条数**算带宽，单次快照容忍 ±2 条，
		// 双方都是多次取中位的才收紧到 ±1。
		noise := 2
		if last.Runs > 1 && prev.Runs > 1 {
			noise = 1
		}
		// 字面口径先判（2026-12-08 审查 low）：判官换尺子的分支以前直接 continue，
		// 把这一轮真正的字面退化一起吞掉（显示成"判官换了，不可直接比"）。
		if prev.FactN > 0 && last.FactN > 0 && prev.FactHit-last.FactHit > noise {
			delta := float64(last.FactHit)/float64(last.FactN)*100 - float64(prev.FactHit)/float64(prev.FactN)*100
			warn("%s —— 事实命中比上次低 %.0f 个百分点（%d 条；上次 %s）", line, -delta,
				prev.FactHit-last.FactHit, countPct(prev.FactHit, prev.FactN))
			continue
		}
		if prev.SessionN > 0 && last.SessionN > 0 && prev.SessionHit-last.SessionHit > noise {
			warn("%s —— 会话命中比上次少 %d 条（上次 %s）", line, prev.SessionHit-last.SessionHit,
				countPct(prev.SessionHit, prev.SessionN))
			continue
		}
		// 判官口径单独比：换判官（或从没有判官变成有）等于换了尺子，不能直接说涨跌。
		if last.JudgeN > 0 && prev.JudgeN > 0 && last.JudgeCmd != prev.JudgeCmd {
			ok("%s —— 判官换了（%s → %s），语义口径不可直接比", line, oneLine(prev.JudgeCmd, 40), oneLine(last.JudgeCmd, 40))
			continue
		}
		// 判官整体没跑成（限流全量漏回）：以前两边都要求 >0，这种"尺子没了"一声不响。
		if prev.JudgeN > 0 && last.JudgeN == 0 {
			ok("%s —— 语义判官这次没跑成（上次 %d 条有结论，这次 0 条），语义口径断了", line, prev.JudgeN)
			continue
		}
		if prev.JudgeN == 0 && last.JudgeN > 0 {
			ok("%s —— 语义判官这次才第一次有结论（%d 条），语义口径没有历史可直比", line, last.JudgeN)
			continue
		}
		// 判官分母变了 = 不可比（2026-12-08 审查 B4）：免费档限流会让 JudgeN 从 58 掉到 37，
		// 41/58 → 24/37 按条数比就是"掉 17 条"的假退化。先判分母，再判涨跌。
		if prev.JudgeN > 0 && last.JudgeN > 0 && prev.JudgeN != last.JudgeN {
			ok("%s —— 判官分母变了（%d→%d），语义比率 %s → %s（不可按条数比）",
				line, prev.JudgeN, last.JudgeN,
				countPct(prev.JudgeHit, prev.JudgeN), countPct(last.JudgeHit, last.JudgeN))
			continue
		}
		// 判官只报数值、不报涨跌（2026-12-08 拍板，取代 12-07 的"语义掉了就报警"）。
		// 理由：同一份快照、同一份代码、同一把尺子连跑 4 次拿到 39/40/41/43
		// （docs/方法-评测与调参.md §二·9），±2 ~ ±3 的带宽盖不住 4 条抖动，
		// 于是"比上次少 3 条"几乎每次都会出现，而它不是回归。判官数照旧显示在行里；
		// 换判官 / 判官分母变了各走上面的独立分支（那是换尺子，不是涨跌）。
		ok("%s", line)
	}
}

// countPct "7/10（70%）"；分母 0 时给 "-"（评测集没带这个字段）。
func countPct(a, b int) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%d/%d（%.0f%%）", a, b, float64(a)/float64(b)*100)
}

// budgetOf 记录里的预算；老记录没有这个字段（0）= 当年的 800 B 口径。
func budgetOf(r store.InjectRecord) int {
	if r.Budget > 0 {
		return r.Budget
	}
	return 800
}

// dbSizeCheck 体检里的「库该不该压实」。
//
// 为什么要有这条：召回除外的第二大成本是磁盘，而 SQLite 的 DELETE（forget --hard、
// 派生层重建、doc 重索引）只把页丢进 freelist，**文件不会缩**。项目里从来没有一条
// 提示告诉用户"该 vacuum 了"，于是库只涨不缩（本机 1.0 GB、trgm 324 MB）。
//
// 判据只认"能回收的比例"：freelist 占 page_count 的 10% 以上才提示（低于这个数
// 跑 VACUUM 是白折腾：1 GB 库要重写一遍，几十秒到几分钟）。
func dbSizeCheck(out io.Writer, warn, ok func(string, ...any), db *store.DB) {
	var freelist, pages, pageSize int64
	if err := db.R().QueryRow(`PRAGMA freelist_count`).Scan(&freelist); err != nil {
		return // 拿不到就当没这项检查，别在体检里造假问题
	}
	if err := db.R().QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil || pages == 0 {
		return
	}
	if err := db.R().QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil || pageSize == 0 {
		return
	}
	size := float64(pages) * float64(pageSize)
	reclaim := float64(freelist) / float64(pages)
	if reclaim > 0.10 {
		warn("库 %.1f GB，其中约 %.0f%% 是可回收空洞（已删数据不缩文件）→ mnemo db compact --vacuum（大库要几十秒，先备份）",
			size/(1<<30), reclaim*100)
		return
	}
	ok("库 %.1f GB（可回收空洞 %.0f%%，无需压实）", size/(1<<30), reclaim*100)
	// 外置正文：召回不读（用 events.text 的 2 KB 前缀），只有 `mnemo blob` 会读 ——
	// 但它能占库 1/7（本机 81 MB / 26.5k 行，30 天前的占 75%）。压缩等级已无油水
	//（default 41% / better 41% / best 39%），唯一杠杆是按龄裁剪，所以只给提示不动数据。
	if st, err := db.BlobStatsOf(time.Now().AddDate(0, 0, -30).UnixMilli()); err == nil && st.Bytes > 0 {
		share := float64(st.Bytes) / size
		// ⚠ 这一项**不建议动**：裁 blob 是有损的（删掉老事件的完整原文），本项目口径是
		// "只在保证质量的前提下压缩" —— 所以这里只报事实，既不报警也不怂恿。
		// 无损手段都量过：去重只省 1%、zstd best 只从 41% 降到 39%。
		if st.Rows > 0 {
			fmt.Fprintf(out, "· 外置正文 %d 行 / %.0f MB（占库 %.0f%%，30 天前的 %.0f MB）：召回不读，只服务 mnemo blob；\n"+
				"  无损压缩已无空间（去重 1%% / zstd best 39%%），裁老的是**有损**操作，默认不做（要用：mnemo db prune --blobs-older 30 --dry）\n",
				st.Rows, float64(st.Bytes)/(1<<20), share*100, float64(st.OldBytes)/(1<<20))
		}
	}
}

// evalManifestSets 读评测集目录里的 eval-sets.txt 白名单（一行一个集名，`#` 注释）。
//
// known=false 表示没有清单：这时**不能**把"没有清单"当成"全都停用"，退回现行为
// （别人克隆下来常常没有这个文件，见 sweepSets 的同一条理由）。
func evalManifestSets(dir string) (sets map[string]bool, known bool) {
	data, err := os.ReadFile(filepath.Join(dir, "eval-sets.txt"))
	if err != nil {
		return nil, false
	}
	sets = map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		sets[setBaseName(name)] = true
	}
	return sets, true
}

// setBaseName 归一成"不带目录、不带 .jsonl"的集名：清单里写 `needles-950`，
// 库里存的是绝对路径 `…/bench/golden/needles-950.jsonl`，两边要能对上。
func setBaseName(p string) string {
	return strings.TrimSuffix(filepath.Base(p), ".jsonl")
}

// checkEvalSnapshots 体检里的「临时目录里躺着多少评测快照」。
//
// 为什么要它（2026-12-06）：/tmp 下堆了 8 份 ~940 MB 的快照（约 7.5 GB，系统盘只剩 28 Gi），
// 每份都带一张名片，看起来"库里有成绩、不过期"，而实际证据早就和现状脱钩。
// 约定：评测快照一律用 `mnemo db backup --keep 3` 产出（它按保留数清理），不再手造。
// 超过 7 天就提示清理 —— 不自动删：快照是别人正在跑的一次实验的证据。
func checkEvalSnapshots(out io.Writer, warn, ok func(string, ...any)) {
	// macOS 上 os.TempDir() 是 /var/folders/…，而人把快照放在 /tmp（同一块盘的另一条路径）。
	// 两边都扫（按真实路径去重）—— 只扫 os.TempDir() 会漏掉真机上那 8 份 ~940 MB 的快照。
	snap := evalSnapshots([]string{os.TempDir(), "/tmp"}, 7*24*time.Hour)
	if snap.n == 0 {
		return
	}
	if len(snap.stale) == 0 {
		ok("评测快照 %d 份 · %s（都在 7 天内）", snap.n, humanBytes(snap.bytes))
		return
	}
	warn("评测快照 %d 份共 %s，其中 %d 份超过 7 天：%s → 约定的做法是 mnemo db backup --keep 3（自动留最近 3 份）",
		snap.n, humanBytes(snap.bytes), len(snap.stale), strings.Join(snap.stale, " · "))
}

// evalSnapshotSet 扫描结果（体检只打印，不删：快照是别人正在跑的一次实验的证据）。
type evalSnapshotSet struct {
	n     int
	bytes int64
	stale []string
}

// evalSnapshots 数一批目录里的评测快照（".db" + 同名 ".snapshot" 名片）。
func evalSnapshots(dirs []string, olderThan time.Duration) evalSnapshotSet {
	var out evalSnapshotSet
	seen := map[string]bool{}
	cutoff := time.Now().Add(-olderThan)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".db") {
				continue
			}
			p := filepath.Join(dir, name)
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				real = p
			}
			if seen[real] {
				continue // /tmp 与 os.TempDir() 常常是同一个地方的两条路径
			}
			seen[real] = true
			m, hasMark := readSnapshotMarker(p)
			if !hasMark {
				continue // 不是评测快照（临时小库、别人的文件），不碰
			}
			fi, err := os.Stat(p)
			if err != nil {
				continue
			}
			out.n++
			out.bytes += fi.Size()
			if time.UnixMilli(m.At).Before(cutoff) {
				out.stale = append(out.stale, fmt.Sprintf("%s（%s，%s 冻结）", name,
					humanBytes(fi.Size()), time.UnixMilli(m.At).Format("01-02 15:04")))
			}
		}
	}
	return out
}
