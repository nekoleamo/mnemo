// Package retrieve 是召回层：两段式检索（三表并行取有界候选 → RRF 融合 → 会话级聚合 → 批取切片）。
//
// 硬约束（2026-11-23 修订，见 docs/M0-验收记录.md）：
//  1. 候选阶段允许「有界相关性排序」（`ORDER BY rank LIMIT 200` 这类，单路 ≤200 行）；
//     **禁止**的是：对最终结果集做相关性排序、以及把 FTS 内置 bm25 跨路混分成总分。
//     跨路融合只认名次（RRF），因为 bm25 分数在不同 tokenizer/表之间不可比。
//  2. 候选阶段只回 rowid，第二段用 substr() 在 SQL 里截断，绝不把整行取回 Go 再切。
//  3. 三路（unicode61 / cjk-bigram / trigram）并行，各自 LIMIT 200，谁先错谁降级，不整体失败。
package retrieve

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nekoleamo/mnemo/internal/domain"
	"github.com/nekoleamo/mnemo/internal/payload"
	"github.com/nekoleamo/mnemo/internal/rank"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

const (
	// candLimit 每路候选条数。有界排序的意义就在这个上限：无论匹配多少行，最多算 200 行。
	candLimit = 200
	// rrfK RRF 常数，取业界默认 60。
	rrfK = 60.0
	// perSessionTop 会话级打分取该会话得分最高的前 N 条事件求和。
	// 离线扫参（950 条自带真值评测集）结论：N=1 明显最好（hit@1 795→850，MRR 0.86→0.91）——
	// 多条弱命中相加会盖过"一条强命中"，而会话级召回的语义就是"哪一次对话讲了这个"。
	// 可用 MNEMO_PER_SESSION_TOP 覆盖。
	perSessionTop = 1
)

// Options 一次召回的参数。
type Options struct {
	Limit   int // 返回几个会话
	Snippet int // 每条切片字节数（SQL 侧按 BLOB 截断，字节预算精确）
	// ExcludeSince 只召回「开始时间早于该毫秒时间戳」的会话；0 = 不过滤。
	// 用途：基线评测时排掉当天正在开发的会话（否则 mnemo 自己的对话会刷屏）。
	ExcludeSince int64
	// Mode 单工具的 mode（recall/context/fix/orient/blame）。空 = recall。
	// 只有 fix/orient 会带上 pro 档向量路（见 vector.go 的三道闸门）。
	Mode string
	// Project 当前项目名（笔记的 project 字段只写短名，如 mnemo/pi）。
	// 空 = 不做项目偏向。**只影响笔记的排序，不过滤**（见 notes.go）。
	Project string
	// Exclude 前缀匹配要排除的会话 id（评测时排掉出题会话本身）。
	// 为什么在候选阶段就排：排在后面再剔会让"名额"被污染会话占掉（limit=8 里 4 个是噪声）。
	// 注意它**放宽 limit**：先按 len(Exclude) 多取，剔完再截到 Limit。
	Exclude []string
	// RelaxedNoteGate 放宽笔记路的"语言闸"：额外认**中英混排的短问句**
	// （`为什么 contextdb 退役` = 5 汉字 + 1 英文词）。
	//
	// 为什么做成显式开关而不是改默认：实测默认开会让 multi-pages **hit@1 14→13、hit@3 18→17**
	// （一条「上下文库已退役」的笔记把三条真值会话挤出前 3 —— 笔记语义上没错，但那个评测集
	// 的真值是会话）。reflect 这类"为什么…"的入口才该开：问题就落在笔记层，
	// 而召回/注入的口径不动（纪律：八套集一条不掉）。
	RelaxedNoteGate bool
	// NoLog 不写 query_log（评测这类"机器批量问"用它）。
	// 理由：反馈摘要是给"用户真的问过什么"看的，把 950 条评测查询混进去，
	// 零命中分析会变成"评测集漏召报告"——那是另一个功能（bench eval 已经做了）。
	NoLog bool
	// AsOf as-of 时刻（毫秒）：只看那一刻已经存在的会话/笔记；0 = 现在（行为与历史一致）。
	// 与 `fact ls --at` 共用同一套时间轴口径（见 temporal.go）。
	AsOf int64
	// Session 当前 harness 会话 id（回声抑制用，P2）：排除 SourceSession == Session 的候选。
	// 空 = 不做回声抑制（老调用方 / 评测路径行为不变）；MNEMO_ECHO=0 也可一键关。
	Session string
}

// DefaultOptions 默认参数：8 个会话 × 480B ≈ 3.8KB，卡在 #7 的 4KB/1000token 预算内。
func DefaultOptions() Options { return Options{Limit: 8, Snippet: 480} }

// EventHit 会话里代表本次命中的那条事件（已截断）。
type EventHit struct {
	EventID int64  `json:"event_id"`
	TurnIdx int    `json:"turn_idx"`
	Role    string `json:"role"`
	Kind    string `json:"kind"`
	Tool    string `json:"tool,omitempty"`
	Text    string `json:"text"`
}

// Hit 一条召回结果 —— 单位是**会话**，不是一个事件。
type Hit struct {
	SessionID string   `json:"session_id"`
	Project   string   `json:"project"`
	Title     string   `json:"title,omitempty"`
	StartedAt int64    `json:"started_at"`
	Score     float64  `json:"score"`
	Matches   int      `json:"matches"` // 该会话命中的事件数
	Lanes     []string `json:"lanes"`
	Event     EventHit `json:"event"`
	// Tail 表示这是"附在末尾的参考"（目前只有外部文档命中）：它**不占排名名额**，
	// 只在渲染时跟在真实命中之后。见 retrieve/docs.go 的 docMode。
	Tail bool `json:"tail,omitempty"`
	// Confidence 这条命中"有多像"的**内容**置信度（0~1，2026-12-05 新增）。
	//
	// 为什么要它：`Score` 是名次融合分（RRF），不携带"有多像" —— 实测 LongMemEval-S 的
	// 每题小库上，正确命中的 top1 与"应弃答"题的 top1 分数**完全相同（都是 0.0666）**，
	// 所以拿 Score 当阈值做弃答闸门是不可能的。Confidence 取两路内容信号的较大值：
	//   · 词法覆盖率 = 查询实词在该会话（笔记则是正文）里出现的比例；
	//   · 向量余弦 = 该会话与查询的余弦（向量路没跑或没命中则为 0）。
	// 默认只暴露、不做任何过滤；`MNEMO_CONF_MIN` > 0 时才按它丢弃低置信命中（= 弃答）。
	Confidence float64 `json:"confidence,omitempty"`
	// HasActiveFact 这条命中是否有 active 事实撑着（事实级核验，P0 2026-12-26；
	// 口径同上：非 as-of 查 state='active'，--as-of 走 valid_at/invalid_at 双时间轴）。
	// 默认不填（`MNEMO_FACT_VERIFY_MODE=off`）；annotate/filter 模式才查一句 SQL。
	// 用途：`recall --json` 暴露、注入块自检（MNEMO_ANSWER_GATE）与弃答诊断。
	HasActiveFact bool `json:"has_active_fact,omitempty"`
	// Provisional 这条命中是**机器自动接受**的笔记（state=provisional，没被人核过）。
	//
	// 为什么要这个位（2026-12-07）：库里 provisional 占笔记召回语料的一半以上，
	// 而渲染时它与 accepted 长得一模一样 —— 模型读到"结论：X"分不出这是人确认过的还是
	// 抽出来的。`MNEMO_NOTE_STATE_TAG=1` 时渲染成"(待核)"。
	Provisional bool `json:"provisional,omitempty"`
	// Body 渲染用的正文（`MNEMO_SNIPPET_EVENTS` > 0 时才填）。
	//
	// 为什么需要它（2026-12-06 实测，bench-tuning §151）：`Event` 是**命中事件**，
	// 而"答案那句"常常在同会话**更近的事件**里 —— 60 条英话题（中文料）里，
	// 期望事实出现在返回文本中的是 **0/60**，而 90% 的会话正文里确实有那句。
	// Body 由 sessions 的最近 N 条散文事件拼成，渲染时优先用它（与 Options.Snippet 无关：
	// 那个是"每条切片多少字节"，这个是"正文用哪段文本"）。
	Body string `json:"body,omitempty"`
	// Weak 表示这条命中的**唯一来源是 OR 兜底轮**（逐词 OR + 覆盖闸门），没有任何精确路/
	// 语义路/笔记/页/卡/文档支撑。语义 =「相关但没把握」，不是「不相关」。
	// 用途：自动注入类 mode（context/inject/fix/orient）默认跳过它 —— 兜底轮能把英文长问的
	// 候选从 0 抬起来（外部集 LongMemEval-S hit@1 0→21/60），但弃答假阳性也从 1/25 涨到 22/25，
	// 而这 22 条全是"话题在、答案不在"的真实会话，词法层分不开（见 docs/方法-评测与调参.md §三）。
	// `recall` 照常返回并标 weak，让调用方自己决定。
	Weak bool `json:"weak,omitempty"`
	// Conflicts 这条笔记**声明为结论相反**的对端（v15，只收 declared 边）。
	// 它不是候选、不参与排名，只在渲染时跟一行提醒（“别把两条矛盾结论一起当依据”）。
	Conflicts []ConflictRef `json:"conflicts,omitempty"`
	// SourceSession 这条命中的来源会话（v27，回声抑制用）：会话命中就是它自己的 SessionID；
	// 笔记命中是 notes.source_session。只做精确相等比较，不匹配同链/同项目。
	SourceSession string `json:"source_session,omitempty"`
}

// ConflictRef 一条“结论相反”的提示（声明边，带证据）。
type ConflictRef struct {
	NoteID   int64  `json:"note_id"`
	Text     string `json:"text"`
	Evidence string `json:"evidence,omitempty"`
}

// Stats 一次召回的度量（进 query_log 的原料）。
type Stats struct {
	LatencyMS int            `json:"latency_ms"`
	Cands     map[string]int `json:"candidates"`
	Returned  int            `json:"returned"`
	Bytes     int            `json:"bytes"`
	// EchoBlocked 回声抑制挡下的候选条数（v27，只记数量不记原文）。
	EchoBlocked int `json:"echo_blocked,omitempty"`
}

// Recaller 持有读连接。
type Recaller struct {
	db *store.DB

	// 本次查询的中间态（覆盖率 / 事件数 / 向量余弦）**不挂在 Recaller 上**：
	// 它在 MCP 里被并发复用，挂字段既串味又会 `concurrent map writes`。见 qstate.go。

	// orphan 笔记（来源会话已不在）：结论可信度降权用，懒加载一次
	orphanOnce sync.Once
	orphan     map[int64]bool

	// 库里有没有规则合成问（没有就整条路不查：省 2 次 FTS，也让默认值可以开着）
	tmplOnce sync.Once
	tmplHas  bool

	// 库里有没有 events_trgm（瘦身库没有）：New 时探一次，子串路据此自己关。
	trgmTable bool

	// 库里有没有标题伪文档（v9；老库未迁移/没建过就整条路不查）
	titleOnce sync.Once
	titleHas  bool

	// 事实向量（R1b 结论行）：与会话向量同一条懒加载策略，换模型/重建后重启生效
	factVecOnce sync.Once
	factVec     *store.FactVectorSet
	factVecErr  error

	// 档位（base 不调模型 / pro 才允许），懒加载一次
	docsOnce  sync.Once
	docsCache bool // 库里有没有文档索引（决定尾部参考默认开不开）

	tierOnce  sync.Once
	tierCache string

	// 域包（阈值/词表来源），懒加载一次：每次查询都读 YAML 太浪费
	packOnce sync.Once
	pack     domain.Pack

	// pro 档向量路：注入的 embedding 实现 + 懒加载的会话向量
	emb          Embedder
	vecOnce      sync.Once
	vecModelOnce sync.Once
	vecModel     *store.VectorSet
	vecErr       error
}

// New 构造召回器。
func New(db *store.DB) *Recaller {
	// 先验权重：库里的校准产物（meta.weights_json）在这里读一次，
	// 之后所有 envFloat 调用点都能看到它（环境变量仍可临时覆盖）。
	LoadWeights(db)
	return &Recaller{db: db, trgmTable: probeTrgmTable(db)}
}

// probeTrgmTable 库里还有 events_trgm 吗。
//
// 为什么要探一次：SlimIndex 把 events_trgm 删了之后，子串路仍然会按 env+字数
// 发 2~6 条必败查询（主路/OR 兜底/PRF），错误在 alive>0 时被丢弃，不报不提示。
// 结果挂在 Recaller 上而不是包级变量：同进程开 slim 库 + 普通库是正常用法，
// 包级状态会被最后一次 New 覆写，普通库会静默失去子串路（2026-12-12 审查）。
func probeTrgmTable(db *store.DB) bool {
	if db == nil || db.R() == nil {
		return true // 探不了就保持旧行为（宁可多发查询，也不要静默关功能）
	}
	// 复用 store.HasTrgm（2026-12-13 审查）：retrieve 不在这里写 SQL，判定只留 store
	// 那一份（同一库两份谓词会各说各话）。错误归 true：探不了宁可多发查询。
	has, err := db.HasTrgm()
	if err != nil {
		return true
	}
	return has
}

// Recall 两段式召回，返回会话级结果。
func (r *Recaller) Recall(ctx context.Context, query string, opt Options) ([]Hit, Stats, error) {
	// 一次查询一个 queryState（覆盖率/事件数/向量余弦）：这些信号**只对这一次查询有意义**，
	// 而且 Recaller 在 MCP 里被并发复用 —— 挂在字段上既串味又会崩进程（见 qstate.go）。
	return r.recall(ctx, query, opt, newQueryState())
}

// recall 是 Recall 的本体，中间态由调用方给（生产恒为一次一个；测试可以拿它检查状态）。
func (r *Recaller) recall(ctx context.Context, query string, opt Options, qs *queryState) ([]Hit, Stats, error) {
	start := time.Now()
	if opt.Limit <= 0 {
		opt.Limit = DefaultOptions().Limit
	}
	if opt.Snippet <= 0 {
		opt.Snippet = DefaultOptions().Snippet
	}
	st := Stats{Cands: map[string]int{}}

	norm := store.Normalize(query)
	bigram := store.Bigrams(norm)

	// 注入档的内部多取（`MNEMO_RERANK_INJECT_TOPN`，默认 0 = 关）：注入只展示 limit 条，
	// 但"对的那条"常常在 4~6 名（§129.9）；多取几段交给重排挑，最后再截回 limit。
	// 其它档位里 limitOut 与 opt.Limit 恒等，行为一位不变。
	limitOut := opt.Limit
	injectTopN := 0
	if opt.Mode == string(ModeInject) {
		if n := injectRerankTopN(); n > opt.Limit {
			injectTopN = n
			opt.Limit = n
		}
	}

	// 向量路预取：embedding 25 ms（p95 35）与词法路 15~44 ms 没有数据依赖，
	// 串行跑等于相加（实测 pro 主链路 p50 41 / p95 102 = base 15/44 + embedding 25/35）。
	// 先发请求、再跑词法路，总时间改由较慢的那条决定。
	vecPre := r.startVectorPrefetch(ctx, query, opt)

	lanes := buildLanes(norm, bigram, false, opt.ExcludeSince, r.trgmTable)
	results, errs := r.runLanes(ctx, lanes, opt.ExcludeSince)

	// AND 全空时退回逐词 OR 再试一次（多词中文按整串短语必 0 命中；英文自然问句逐词 AND 也必 0）。
	// 两个坑都踩过：
	// ① 原只在「≥8 汉字」触发 → 英文长问候选恒为 0（LongMemEval-S base 原句 59/60 题候选 = 0）；
	// ② 兜底结果若与精确/语义通道等权竞争，200 条 OR 候选会把唯一一条精确命中挤到第 2 名
	//    （实测 en-80 hit@1 40→2、en-holdout 29→1）→ 因此兜底轮带折扣权重 MNEMO_OR_W（默认 0.3）。
	var orLanes []lane
	var orResults [][]int64
	weakIDs := map[int64]bool{}
	if lexicalRows(results) == 0 && orFallbackOK(norm) {
		orLanes = buildLanes(norm, bigram, true, opt.ExcludeSince, r.trgmTable)
		var orErrs []error
		orResults, orErrs = r.runLanes(ctx, orLanes, opt.ExcludeSince)
		// 英文分支补一层「会话级实词覆盖」闸门（AND-lite）：兜底候选的 bm25 名次只反映
		// "一个常用词命中"，实测不加它 hit@1 2/60、加它 18/60（见 orfallback.go 顶部）。
		if !longCJKQuery(norm) && envInt("MNEMO_OR_COVER_GATE", 1) == 1 {
			var cerr error
			orResults, cerr = r.coverageFilter(ctx, norm, orResults)
			if cerr != nil {
				return nil, st, cerr
			}
		}
		errs = append(errs, orErrs...)
	}

	// PRF：只在第一轮"饿着"的时候补一轮，且权重只有正路的 1/3。
	// 实测：无条件启用 + 等权会把 hit@1 从 851 打到 735（扩展词把精确命中挤掉）。
	weights := make([]float64, len(results))
	cntW := envFloat("MNEMO_LANE_COUNT_W", 0.3)
	orW := envFloat("MNEMO_OR_W", 0.3)
	for i, ln := range lanes {
		if strings.HasSuffix(ln.name, "_cnt") {
			weights[i] = cntW
			continue
		}
		weights[i] = 1.0
	}
	// 兜底轮的 lane 接在正路之后，权重单独给（见上方注释）。
	// 按总预算摊到各路：兜底轮的 lane 数会变（现在 5 路：fts/cjk/trgm + 两个会话聚合路），
	// 每路都给 orW 会让"5 路全中"的 weak 会话拿到 5×orW，实测能反超 synth 命中
	// （en-80 hit@1 37→36）。摊薄后一个会话最多拿 orW，与原来的量纲对齐。
	orPerLane := orW / float64(len(orResults)+1)
	for range orResults {
		weights = append(weights, orPerLane)
	}
	orStart := len(results) // 兜底轮在 results 里的起始下标（标记 weak 用）
	lanes = append(lanes, orLanes...)
	results = append(results, orResults...)
	// 部分证据准入（`MNEMO_PARTIAL_TERMS=1`，默认关）：多词查询再跑"缺一个词"的子集 AND，
	// 命中的会话带折扣权重进候选池。
	//
	// 为什么需要（2026-12-01 实测，bench-tuning §126.3）：词法路是**全部词 AND**，
	// 而多证据题的真值常常只含查询里的一部分词（`conflicts · skills · collision` 的真值有
	// conflicts/skills 却没有 collision）→ 它一条都进不了池；OR 兜底只在"AND 全空"时触发，
	// 这里 AND 有一堆命中，所以永远轮不到它。实测把 `MNEMO_OR_MIN_WORDS` 从 4 降到 3 **零变化**。
	//
	// 为什么默认关：这是**新增候选**，会稀释精确集的头部（精确查询要的是"全词命中"）。
	// 判据看 bench：multi-pages R@8 涨 且 needles 假阳性 0 / hit@1 不掉。
	if envInt("MNEMO_PARTIAL_TERMS", 0) == 1 && lexicalRows(results) > 0 {
		if subs := partialTermSubsets(norm); len(subs) > 0 {
			var subResults [][]int64
			var subLanes []lane
			for _, sub := range subs {
				ls := buildLanes(sub, store.Bigrams(sub), false, opt.ExcludeSince, r.trgmTable)
				if len(ls) == 0 {
					continue
				}
				rs, rerrs := r.runLanes(ctx, ls, opt.ExcludeSince)
				subLanes = append(subLanes, ls...)
				subResults = append(subResults, rs...)
				// errs / results / lanes 三者长度必须一致（后面按下标取），runLanes 保证一路一个。
				errs = append(errs, rerrs...)
			}
			if len(subResults) > 0 {
				// 折价并入：子集命中的证据强度低于"全词命中"，给正路的 1/4。
				pw := envFloat("MNEMO_PARTIAL_W", 0.25) / float64(len(subs)+1)
				for range subResults {
					weights = append(weights, pw)
				}
				results = append(results, subResults...)
				lanes = append(lanes, subLanes...)
			}
		}
	}

	// 三路全错才算失败；单路错降级继续（doctor 通过 query_log 观察）
	alive := 0
	var firstErr error
	for i, lane := range lanes {
		if !lane.ok || lane.arg == "" {
			continue
		}
		if errs[i] != nil {
			if firstErr == nil {
				firstErr = errs[i]
			}
			continue
		}
		alive++
		st.Cands[lane.name] = len(results[i])
	}
	if alive == 0 && firstErr != nil {
		return nil, st, fmt.Errorf("三路检索全部失败: %w", firstErr)
	}

	// 事件级 RRF（只按名次倒数求和，不混 bm25 分数）
	scores := map[int64]float64{}
	lanesOf := map[int64][]string{}
	k := envFloat("MNEMO_RRF_K", rrfK)
	for i, list := range results {
		w := 1.0
		if i < len(weights) {
			w = weights[i]
		}
		isOR := orStart < len(results) && i >= orStart
		for rank, id := range list {
			scores[id] += w / (k + float64(rank+1))
			lanesOf[id] = append(lanesOf[id], lanes[i].name)
			// 只有兜底轮命中 → 候选够宽但没把握；自动注入类 mode 会跳过（见 Hit.Weak）。
			// 只标**新开的英文分支**：中文长句兜底是上线就有的行为，标成 weak 等于改掉
			// 现有用户的注入结果 —— 那不是这次改动的目标，也过不了「八套 + inject 不变」的判据。
			if isOR && !longCJKQuery(norm) {
				weakIDs[id] = true
			}
		}
	}
	// Doc2Query 路 + 双语锚点路：都必须在「没有事件候选就早退」之前跑，
	// 释义类查询恰恰是事件一条都不命中的那种。
	synth, err := r.synthHits(ctx, query, norm, bigram)
	if err != nil {
		return nil, st, err
	}

	var ids []int64
	for id := range scores {
		ids = append(ids, id)
	}
	// 笔记路：补"语料里根本没有"那一类（只有结论、没有过程的笔记型会话）。
	// 必须在「没有事件候选就早退」之前跑 —— 一条事件都没命中的问题，恰恰可能答案在笔记里。
	// 词法候选数 = 三路之和：关系通道（M4）只在"词法饿着"时开，与 onehop 同一道门。
	nLexical := st.Cands["fts"] + st.Cands["cjk"] + st.Cands["trgm"]
	noteBonus := r.noteHits(ctx, norm, opt.Project, nLexical, opt.RelaxedNoteGate)
	// 页路：一段过程/一个主题的聚合（成员是会话）。默认权重 0（关闭），
	// 打开后才参与 —— 页层先建起来、能量分，再决定它值多少权重。
	pageBonus := r.pageHits(ctx, norm, opt.Project)
	// 卡路：会话级摘要（title + 结论 + 文件 + 命令）。它加的是**真实会话**的分，
	// 专治"整段话没有词面重叠、但摘要里说清楚了"的复述查询。
	cardBonus := r.cardHits(ctx, norm, opt.Project, len(ids))
	// 外部文档路：**只在 mix 模式下**才进主排名（tail 模式在结果裁剪后单独挂尾部）。
	// 以前这里无条件算 docHits —— tail 模式下白查 2×200 条候选、取 400 段，
	// 实测把自然语言查询的 p50 从 10 拉到 17 ms，而结果直接被丢弃。
	docBonus := map[string]float64{}
	if docMode() == "mix" {
		docBonus = r.docHits(ctx, norm)
	}
	// pro 档向量路：只有 fix/orient（或显式 `MNEMO_VECTOR_MAIN=1`）且打开时才动，
	// 会调一次本机 embedding 服务。`MNEMO_VECTOR_FALLBACK=1` 时只在词法路饿着时才付这笔延迟
	// —— 释义/复述类恰恰是"一条事件都没命中"的那种，而其余查询一分钱不花。
	// "词法够不够用"要看**强候选**（有精确/语义支撑的），不是看候选总数：
	// OR 兜底一开，任何长问都会有几百条 weak 候选，用总数当闸门等于向量路永不触发
	// （实测 LongMemEval 12 题：fallback 模式 hit@1 10→5）。
	lexStrong := len(ids) - len(weakIDs)
	var vecBonus map[string]float64
	if !vectorFallbackGate() || lexStrong < envInt("MNEMO_VECTOR_WEAK", 20) ||
		(envInt("MNEMO_VECTOR_ON_WEAK", 1) == 1 && len(ids) > 0 && lexStrong == 0) {
		vecBonus = r.vectorHitsPrefetched(ctx, query, opt, vecPre, qs)
	}
	if len(ids) == 0 && len(synth) == 0 &&
		len(vecBonus) == 0 && len(noteBonus) == 0 && len(pageBonus) == 0 &&
		len(cardBonus) == 0 && len(docBonus) == 0 {
		st.LatencyMS = int(time.Since(start).Milliseconds())
		return nil, st, nil
	}

	// 事件 → 会话归并 + 打分先验所需的最小投影（只取 id/会话/路径/角色，不取文本）
	meta, err := r.metaOf(ctx, ids)
	if err != nil {
		return nil, st, err
	}
	byID := make(map[int64]string, len(meta))
	for id, m := range meta {
		byID[id] = m.sessionID
	}
	pr := PriorFromEnv()
	prs := priorsForSession()
	titles, err := r.titleHits(ctx, norm)
	if err != nil {
		return nil, st, err
	}

	// 会话级聚合：同一会话取分数最高的 perSessionTop 条事件求和（防长会话靠条数刷分），
	// 并记住分数最高的那条当代表事件。
	groups := map[string]*sessionAgg{}
	for _, id := range ids {
		sid, ok := byID[id]
		if !ok {
			continue
		}
		g := groups[sid]
		if g == nil {
			g = &sessionAgg{lanes: map[string]struct{}{}}
			groups[sid] = g
		}
		g.n++
		// 兜底轮来的事件不算强证据：整条会话只有它命中时，这条命中就是 weak。
		if weakIDs[id] {
			g.orN++
		} else {
			g.strong = true
		}
		for _, l := range lanesOf[id] {
			g.lanes[l] = struct{}{}
		}
		if _, ok := titles[sid]; ok {
			g.titleHit = true
			g.strong = true
		}
		g.top = append(g.top, scores[id]+pr.eventBonus(norm, meta[id]))
		// 代表事件 = 该会话里分数最高的那条（展示/注入/可读化都基于它）。
		// 早先这里写成 `scores[id] > scores[id]`（恒假），于是只有第一条生效，
		// 代表事件实际取决于 map 遍历顺序 —— 每次召回可能给出不同的片段。
		if g.best == 0 || scores[id] > g.bestScore {
			g.best, g.bestScore, g.bestTS = id, scores[id], meta[id].ts
		}
	}

	// 四条增强通道（合成问 / 向量 / 笔记 / 页）只加会话分，不改量纲。
	// 注意 lane 名字必须记进已有候选——以前只有"新建会话"时才写 lane，于是同时被
	// 词法路和增强路命中的会话只会显示 cjk，"到底谁捞回来的"就看不出来了。
	// 混排模式（MNEMO_DOC_MODE=mix）下 docBonus 直接进下面的通道表：它本来就是会话/段混合键，
	// 以前这里还多复制了一遍 map 并配一个空的 defer —— 纯浪费。
	// 两个**冲突消解**旋钮（§61）。都只减不增，默认关（0 = 不动现状）。
	//
	// RERANK：向量只做重排 —— 只给**词法路已经捞回来的会话**加分，不引入新会话。
	//   动机：w≥4.0 时复述 @1 还能 +2，但 notes-20 掉 3 条。若向量的职责从"发现"
	//   改成"排序"，它就没法再用"语义相近"把无关会话拉进 top1。
	// NOTE_DAMP：命中笔记时把会话侧向量 bonus 乘上这个系数（0<f<1）。
	//   动机：笔记是人确认过的结论，命中笔记说明用户在找结论；此时向量把过程会话
	//   顶上去就是错位的（实测 w=4.0 时 notes-20 10/10/10 → 7/8/9）。
	if f := envFloat("MNEMO_VECTOR_NOTE_DAMP", 0); f > 0 && f < 1 && len(noteBonus) > 0 {
		for sid := range vecBonus {
			vecBonus[sid] *= f
		}
	}
	if envInt("MNEMO_VECTOR_RERANK", 0) == 1 {
		for sid := range vecBonus {
			if _, ok := groups[sid]; !ok {
				delete(vecBonus, sid)
			}
		}
	}
	for _, ch := range []struct {
		name string
		set  map[string]float64
	}{{"doc", docBonus}, {"synth", synth}, {"vector", vecBonus}, {"note", noteBonus},
		{"page", pageBonus}, {"card", cardBonus}} {
		if len(ch.set) == 0 {
			continue
		}
		st.Cands[ch.name] = len(ch.set)
		for sid, bonus := range ch.set {
			// 只有增强路命中、没有事件命中时也要成为候选（hydrate 会补代表事件）
			g := groups[sid]
			if g == nil {
				g = &sessionAgg{lanes: map[string]struct{}{}}
				groups[sid] = g
			}
			g.lanes[ch.name] = struct{}{}
			g.strong = true // 语义/笔记/页/卡/文档支撑 → 不是兜底真空里的孤立命中
			g.top = append(g.top, bonus)
		}
	}

	// 会话级覆盖 lane（T6，`MNEMO_COV_LANE_W`，默认 0 = 关）：按「会话里出现过几个实词」
	// 直接建候选，专治"词散在不同事件、事件级 AND 招不回来"的那类真值（bench-tuning §129.5 的 A 类）。
	// 放在增强通道之后：它只加候选与折价分，不改名次；词太泛（集合 > MNEMO_COV_LANE_MAX）时自己退。
	if opt.Mode != string(ModeInject) {
		if laneHits := r.covLane(ctx, query, norm); len(laneHits) > 0 {
			for sid, bonus := range laneHits {
				g := groups[sid]
				if g == nil {
					g = &sessionAgg{lanes: map[string]struct{}{}}
					groups[sid] = g
				}
				g.lanes["covlane"] = struct{}{}
				g.top = append(g.top, bonus)
			}
			st.Cands["covlane"] = len(laneHits)
		}
	}

	sids := make([]string, 0, len(groups))
	for sid := range groups {
		sids = append(sids, sid)
	} // 同分时的次序：默认按 id（确定性、可复现）；
	// MNEMO_TIE_RECENCY=1 时按代表事件时间倒序（改动极小：只影响精确同分的会话，
	// 加性"近因先验"实测是有害的，见 docs/bench-tuning.md——它会整体偏向今天的开发会话）。
	tieRecency := envInt("MNEMO_TIE_RECENCY", 0) == 1
	// 会话分一次算完再排：以前把 sum() 放在比较器里，每次比较都复制并排序该会话的
	// 分数切片、还顺带读一次环境变量 —— O(S log S) 次 O(K log K)，会话一多就是 CPU 热点。
	topN := envInt("MNEMO_PER_SESSION_TOP", perSessionTop)
	rows := make([]candRow, 0, len(sids))
	for _, sid := range sids {
		g := groups[sid]
		rows = append(rows, candRow{sid, g.sum(prs, topN), g.bestTS})
	}
	sortRows := func() {
		sort.Slice(rows, func(a, b int) bool {
			if rows[a].score != rows[b].score {
				return rows[a].score > rows[b].score
			}
			if tieRecency && rows[a].bestTS != rows[b].bestTS {
				return rows[a].bestTS > rows[b].bestTS
			}
			return rows[a].sid < rows[b].sid
		})
	}
	sortRows()
	// 覆盖率**打分**（T1，`MNEMO_COV_SCORE_W`，默认 0.5；设 0 = 完全回滚）：头部 N 条按「查询实词覆盖」打折。
	//
	// 动机：`multi-pages` 剩下的漏召是「只含查询里部分词」的会话 —— 把它们塞进池子
	// （`MNEMO_PARTIAL_TERMS=1`）只涨 0.01，因为排序不认「覆盖 2/3 词」；覆盖率重排也没用，
	// 那批会话根本不在头部（实测 rank 15/20）。所以要动的是分数，且要覆盖到头部 40 条。
	// 因子只落在这个排序用的分数上；尾部不在头部 N 条里 → 一票不动。
	var covFactors map[string]float64
	if opt.Mode != string(ModeInject) {
		headN := envInt("MNEMO_COV_SCORE_TOP", 40)
		if headN > len(rows) {
			headN = len(rows)
		}
		headSids := make([]string, 0, headN)
		for _, row := range rows[:headN] {
			if isPseudoID(row.sid) {
				continue // 笔记/页/文档没有 events 文本，算不出覆盖
			}
			headSids = append(headSids, row.sid)
		}
		fs, cerr := r.covScoreFactors(ctx, query, norm, headSids)
		if cerr != nil {
			return nil, st, cerr
		}
		if len(fs) > 0 {
			for i := range rows {
				if f, ok := fs[rows[i].sid]; ok {
					rows[i].score *= f
				}
			}
			sortRows()
			covFactors = fs
		}
	}
	sids = sids[:0]
	for _, r := range rows {
		sids = append(sids, r.sid)
	}
	// 家族通道（**默认开**，`MNEMO_FAMILY_EXPAND=0` 回滚，见 familyexpand.go）：把家族整块提到头部。
	// **位置必须在“建 sids / 截断到 Limit”之前**：只在头部 8 条里找种子的话，
	// 9~40 名里那批子会话永远补不进来（2026-12-07 实测只从 R@8 0.13 抬到 0.19）。
	// 提升后的会员自己没有分（没被查询命中），借家族里名次最高那条的分打折；
	// 分单独记在 famScore 里，不给它们造假 group。
	var famScore map[string]float64
	if familyExpandOn() && opt.Mode != string(ModeInject) {
		if rows, famScore = r.familyExpandRows(rows, &st); len(famScore) > 0 {
			sids = sids[:0]
			for _, rr := range rows {
				sids = append(sids, rr.sid)
			}
		}
	}
	// 引用链 1-hop 传播（`MNEMO_ONEHOP`）已判负并删除（2026-12-07）：
	// 全量集上一字不变（w=0.1），权重抬到 1.0/3.0 反而 needles −8、notes-20 −2，
	// 根因是链接图太稀（124 条笔记 32 条边）。结论与数字留在 docs/设计取舍.md §2 与
	// docs/方法-评测与调参.md；重开的前提是**建边覆盖先上来**，那时按当时的账本重写，
	// 而不是复活这段代码（它带着三个旋钮和一条"只在词法饿着时开"的坏闸门）。
	// 标题伪文档通道（v9）：**排完再重排**，不参与上面的分数加总。
	//
	// 为什么不加权重：这条通道单独用是 20~22/60 @1（复述），比现状 12 好得多；
	// 但把它当成"又一路加分"塞进主分数时，无论权重取 0.6 还是 3.0 都不行 ——
	// 0.6 淹没在向量(2.8)/合成问(0.8) 的量纲里没作用，3.0 时它的错命中（@1 精度只有 1/3）
	// 直接把复述 h3 从 32 打到 17。仿真里有效的是**名次层融合**，这里就照做：
	// 前 K 名按 RRF(主名次, 标题名次) 重排，其余不动。
	if tl := r.titleLaneHits(ctx, norm); len(tl) > 0 {
		sids = rerankByTitleLane(sids, tl, envInt("MNEMO_TITLE_RERANK_TOP", 20), envFloat("MNEMO_PRIOR_TITLE_LANE", 1.0))
		if len(tl) > 0 {
			st.Cands["title"] = len(tl)
		}
	}
	if len(opt.Exclude) > 0 {
		kept := sids[:0]
		for _, sid := range sids {
			if !excludedPrefix(sid, opt.Exclude) {
				kept = append(kept, sid)
			}
		}
		sids = kept
	}
	// 回声抑制（P2）：默认排除 SourceSession == 当前会话的候选（精确相等，不碰同链/同项目）；
	// MNEMO_ECHO=0 一键逃生；不传 Session 时行为与历史一致（评测 --exclude-sessions 语义不变）。
	if len(sids) > 0 {
		kept, blocked, eerr := r.filterEchoSids(sids, opt.Session)
		if eerr != nil {
			return nil, st, eerr
		}
		sids = kept
		st.EchoBlocked += blocked
	}
	// as-of 条件必须在这里落地（2026-12-27 审查）：以前只有末尾的 filterAsOf，
	// 名额先被 as-of 之后的新会话占掉、再在末尾丢掉 → 返回条数少于 Limit 且不回填。
	if opt.AsOf > 0 && len(sids) > 0 {
		sids = r.filterSidsAsOf(ctx, sids, opt.AsOf)
	}
	if len(sids) > opt.Limit {
		sids = sids[:opt.Limit]
	}

	best := make(map[string]int64, len(sids))
	for _, sid := range sids {
		if g := groups[sid]; g != nil {
			best[sid] = g.best
		}
	}
	hits, err := r.hydrate(ctx, sids, best, opt.Snippet, query)
	if err != nil {
		return nil, st, err
	}
	for i := range hits {
		g := groups[hits[i].SessionID]
		if g == nil {
			// 家族通道补进来的会话没被查询命中过，没有 group（也就没有分与 lane）。
			//
			// orN=1 是**故意**的（2026-12-08 审查）：这条命中在词法上是零证据（Matches=0），
			// 以前它带着 Weak=false 进自动上下文类 mode，绕过了 dropWeakFor 的"宁缺毋滥"口径。
			// 标成 weak 之后：ModeContext/Fix/Orient/Inject 会丢掉它，recall 的结构化输出
			// 与评测仍看得见（dropWeakFor 在渲染层，不动召回）。
			g = &sessionAgg{lanes: map[string]struct{}{}, orN: 1}
		}
		sc := g.sum(prs, topN)
		if f, ok := covFactors[hits[i].SessionID]; ok {
			sc *= f // 名次与分数必须同源，否则 Hit.Score 与名次自相矛盾
		}
		if f, ok := famScore[hits[i].SessionID]; ok {
			sc = f // 家族通道补进来的会话没有自己的分：用它在插入点借来的那个
			// lane 必须落到 Hit 上：coverageRerank 靠它认出族员并钉住槽位
			// （2026-12-09 审查：以前只有 st.Cands 计数，Hit.Lanes 里没有 → hasLane 恒 false，
			// 钉槽位形同虚设，族员被 w=1 的覆盖键压到窗口末尾）。
			hits[i].Lanes = append(hits[i].Lanes, "family_expand")
		}
		hits[i].Score = sc
		hits[i].Matches = g.n
		hits[i].Weak = g.weak()
		for l := range g.lanes {
			hits[i].Lanes = append(hits[i].Lanes, l)
		}
		sort.Strings(hits[i].Lanes)
		st.Bytes += len(hits[i].Event.Text)
	}
	// 名次层重排（D3）：头部按「原分 × 实词覆盖」重排，只动名次、不动分数与候选集。
	// **必须在上面这个打分循环之后**：hydrate 出来的 Hit.Score 还是 0，掺原分等于白掺。
	// 依据：兜底之后仍有 13/60 题的正确会话落在 2~8 名，其中 9 题的覆盖度本来就比第一名高。
	if reranked, rerr := r.coverageRerank(ctx, query, norm, hits, qs); rerr == nil {
		hits = reranked
	}
	// 本地 cross-encoder 重排（可选通道，默认关）：头部按"这段能不能回答这句话"重排。
	// 放在覆盖重排之后：覆盖是**零模型**的廉价先验，cross-encoder 更强但要走服务，
	// 两者都只动名次，顺序上让更强的那个最后说话（前一条的结论见 coverageRerank 注释）。
	//
	// **不扩候选**：只在已经返回的这些里重排。曾经试过"先把深度抬到 20 再重排"，
	// 实测更差（en-holdout 37→26：把 9~20 名里"分高但不对"的会话顶上来），而且改动
	// 候选集会破坏"通道只动名次"的纪律。
	// inject 档默认不开重排：注入只展示 3 条、丢弃尾部，顺序几乎不影响命中（bench inject 开/关
	// 四组数逐项不变），而每轮注入的 p50 会从 59 → 124 ms（3 段重排 ≈ 65 ms/轮）。
	// **但** `MNEMO_RERANK_INJECT_TOPN>0` 时放开（§129.9：注入的 13 条召回缺口里 5 条在 4~6 名，
	// 只有"多取几段 + 重排挑"能吃到）。此时语言闸门也一并放开：注入查询多是英文长句，
	// `rerankLangOK` 的"只对中文"默认值会直接把它挡掉。
	injectRerank := opt.Mode == string(ModeInject) && injectTopN > 0
	if r.rerankOn() && (opt.Mode != string(ModeInject) || injectRerank) &&
		(injectRerank || rerankLangOK(query)) && rerankWorthIt(hits) {
		topN := rerankTopN()
		if injectRerank {
			topN = injectTopN
		}
		if reranked, ok := r.rerankHeadN(ctx, query, hits, topN); ok {
			hits = reranked
			st.Cands["rerank"] = len(hits)
		}
		if len(hits) > opt.Limit {
			hits = hits[:opt.Limit]
		}
	}
	// 重排没跑（服务没起/闸门没过）也必须截回对外承诺的条数，否则注入块会多放条目。
	if injectTopN > 0 && len(hits) > limitOut {
		hits = hits[:limitOut]
	}
	// 外部文档命中挂尾（tail 模式）：**不占排名名额**。
	//
	// 为什么必须挂在末尾而不是参与排名：文档段和会话是两个证据体系。
	// 实测混排时，路径类查询（`/Users/…/Plan/pi-a…`）的 doc 段能拿 0.13 分压过会话，
	// 精确集 hit@1 858→823、notes-20 10→7、p95 45→93 ms —— 抢的是别人该在的位置。
	// 挂尾之后这些指标**结构上不可能受影响**（doc 永远排在真实命中之后），
	// 同时"顺带看见相关文档"这个价值还留着。
	// inject 档不算 doc 尾部：注入会丢弃 Tail（见 cmd/mnemo/inject.go），
	// 算了纯浪费 —— 而 inject 是每轮都要跑的路径，这几毫秒必须省。
	// 页通道（P3-2，默认关）：查询命中一个页时，把该页的成员会话补进头部。
	// 放在重排之后、文档尾之前：文档尾是“另算一类”，而页成员是会话，得参与名次。
	if pageExpandOn() {
		hits = r.pageExpand(ctx, query, hits, opt, &st)
	}
	if docMode() == "tail" && opt.Mode != string(ModeInject) && r.docTailOn() {
		if tail := r.hydrateDocTail(ctx, query, opt); len(tail) > 0 {
			hits = append(hits, tail...)
			st.Cands["doc_tail"] = len(tail)
		}
	}
	// 置信度（见 Hit.Confidence）：只给真正会返回的那几条算，成本与条数成正比。
	if len(hits) > 0 {
		r.fillConfidence(ctx, norm, hits, qs)
		// 弃答闸门（`MNEMO_CONF_MIN`，默认 0 = 关）：低于阈值的不返回。
		// 语义是"宁可空着，也不拿像但不沾边的东西当证据" —— 与注入的 --min-score 同一意图，
		// 但判据换成内容置信度（Score 是名次分，分不开）。
		if minConf := envFloat("MNEMO_CONF_MIN", 0); minConf > 0 {
			kept := hits[:0]
			for _, h := range hits {
				if h.Tail || h.Confidence >= minConf {
					kept = append(kept, h)
				}
			}
			st.Cands["abstain_dropped"] = len(hits) - len(kept)
			hits = kept
		}
	}
	// 事实级核验（P0）：默认 off = 不查库、不打标（行为与历史完全一致）。
	if len(hits) > 0 {
		before := len(hits)
		hits = r.fillFactVerify(hits, opt.AsOf)
		if n := before - len(hits); n > 0 {
			st.Cands["fact_verify_dropped"] = n
		}
	}
	// 时间推理检索侧（P5，默认全关）：as-of 时间约束 + 显式旋钮的时间方向重排。
	if opt.AsOf > 0 && len(hits) > 0 {
		hits = r.filterAsOf(hits, opt.AsOf)
	}
	if temporalRerankOn() && len(hits) > 1 {
		hits = temporalRerank(hits, temporalDirection(query))
	}
	st.Returned = len(hits)
	st.LatencyMS = int(time.Since(start).Milliseconds())
	return hits, st, nil
}

// fillConfidence 给每条命中算内容置信度（词法覆盖 vs 向量余弦取大）。
//
// 笔记命中没有 events 行，覆盖度直接按命中正文（Event.Text）算 —— 它就是结论本身。
func (r *Recaller) fillConfidence(ctx context.Context, norm string, hits []Hit, qs *queryState) {
	// 词法覆盖用 `queryTokens`（CJK 走 bigram、英文走词），而不是 contentTerms ——
	// 后者只认英文实词，中文查询会得到空列表，置信度就只剩向量余弦了（2026-12-05 踩过）。
	terms := queryTokens(norm)
	var sids []string
	for _, h := range hits {
		if !strings.HasPrefix(h.SessionID, "note:") && !h.Tail {
			sids = append(sids, h.SessionID)
		}
	}
	cover := map[string]float64{}
	if len(terms) > 0 && len(sids) > 0 {
		if m, err := r.sessionCoverage(ctx, terms, sids, qs); err == nil {
			cover = m
		}
	}
	for i := range hits {
		h := &hits[i]
		c := 0.0
		if strings.HasPrefix(h.SessionID, "note:") {
			if len(terms) > 0 {
				low := strings.ToLower(h.Event.Text)
				n := 0
				for _, t := range terms {
					if strings.Contains(low, t) {
						n++
					}
				}
				c = float64(n) / float64(len(terms))
			}
		} else {
			c = cover[h.SessionID]
		}
		if v := qs.vecSim(h.SessionID); v > c {
			c = v
		}
		h.Confidence = math.Round(c*1000) / 1000
	}
}

// sessionAgg 会话级聚合中间态。
type sessionAgg struct {
	n         int
	top       []float64 // 该会话各命中事件的（RRF + 先验）分数
	best      int64
	bestScore float64
	bestTS    int64 // 代表事件的时间（近因先验用）
	lanes     map[string]struct{}
	titleHit  bool
	// strong 这条会话有兜底轮以外的证据（精确路/语义路/笔记/页/卡/文档/标题）；
	// orN 兜底轮贡献了几个事件。两者合起来判 weak，见 hit.Weak。
	strong bool
	orN    int
}

// weak 只有兜底轮命中、且没有任何更强的证据支撑。
func (g *sessionAgg) weak() bool { return g.orN > 0 && !g.strong }

// sessionPriors 会话级先验的权重（每次召回读一次环境变量：
// 以前是在 sum() 里读 env + getenv，排序比较里每次都要读一遍，纯浪费）。
type sessionPriors struct {
	title    float64
	recency  float64 // 时间衰减的最大加分（越大越偏向近期）
	halfLife float64 // 衰减半衰期（天）
	matches  float64 // 多命中加成：w*log(1+n)
	now      int64
}

func priorsForSession() sessionPriors {
	return sessionPriors{
		title:    envFloat("MNEMO_PRIOR_TITLE", 0.040),
		recency:  envFloat("MNEMO_PRIOR_RECENCY", 0.0),
		halfLife: envFloat("MNEMO_PRIOR_RECENCY_HALF", 30),
		matches:  envFloat("MNEMO_PRIOR_MATCHES", 0.0),
		now:      store.NowMS(),
	}
}

// sum 取最高的 topN 条分数之和，再加三条会话级先验（topN 由调用方算好，见 Recall）。
func (g *sessionAgg) sum(p sessionPriors, topN int) float64 {
	top := append([]float64(nil), g.top...)
	sort.Sort(sort.Reverse(sort.Float64Slice(top)))
	if len(top) > topN && topN > 0 {
		top = top[:topN]
	}
	var s float64
	for _, v := range top {
		s += v
	}
	if g.titleHit {
		s += p.title
	}
	// 多命中：同一会话里 n 条事件提到查询词，说明它就是"讲这件事"的那一次。
	// 用 log 压住长会话（30 条命中不该比 3 条强 10 倍），n=1 时不加分。
	if p.matches != 0 && g.n > 1 {
		s += p.matches * math.Log1p(float64(g.n-1))
	}
	// 近因：越近的会话越可能是"你要找的那次"（但实测整体加权有害，见 registry）。
	// 用半衰期衰减而不是硬性"只看最近 N 天"，避免老语料整体失效。
	if p.recency != 0 && g.bestTS > 0 && p.now >= g.bestTS {
		hl := p.halfLife
		if hl <= 0 {
			hl = 30
		}
		ageDays := float64(p.now-g.bestTS) / 86400000.0
		s += p.recency / (1 + ageDays/hl)
	}
	return s
}

// synthHits 「离线合成问」路：查询命中 session_queries 的会话 ID 与加分。
//
// 按 source 分成两条独立的权重通道（默认只有 doc2query 那条开着）：
//   - doc2query：模型生成的问句，逐条是"用户可能怎么问"，质量高 → 权重 0.8 可与事件命中同台竞争；
//   - template ：`mnemo synth rules` 用模板翻出来的问句，几乎每句都带着会话标题的原词，
//     于是它命中"标题类查询"时会一次性捞一批会话、把事件级的精确命中挤出 top1
//     （实测：模板问 w=0.8 时精确集 hit@1 852→700）。所以它必须单独一个更低（默认关）的权重。
func (r *Recaller) synthHits(ctx context.Context, query, norm, bigram string) (map[string]float64, error) {
	out := map[string]float64{}
	// w 的量纲与"一条候选路"一致（1.0 ≈ 1/61 的名次分），不是小的加分项：
	// 合成问命中是强信号，要能和事件命中同台竞争。
	wModel := envFloat("MNEMO_PRIOR_SYNTH", 0.8)
	wTmpl := envFloat("MNEMO_PRIOR_TEMPLATE", 0.2)
	// 英文关键词（source='doc2query-en'）：给"中文记忆 + 英文提问"的跨语言召回用。
	// **只服务英文查询** —— 中文查询吃这批英文词是纯噪声（实测 needles 669→664、xling 67→65）。
	// 英文关键词通道的权重比中文合成问（0.8）高：它索引的是**短语**（"homebrew update slow"），
	// 一条短语命中比"中文 bigram 重叠"强得多。实测（en-80 / en-holdout 的 @1）：
	//   0.8 → 29 / 22 · 1.6 → 34 / 24 · 2.4 → 34 / 25（到 2.4 饱和）
	// 四套中文集的守卫一条不动（needles 669 在所有档位都稳），所以取饱和点 2.4。
	wEn := envFloat("MNEMO_PRIOR_SYNTH_EN", 2.4)
	// 三道门：① 只服务英文查询（中文查询吃英文词是纯噪声）；
	// ② 精确标识符型查询不接（答案是逐字命中，英文关键词会抢名次）；
	// ③ **pro 档不接** —— 向量路本身就是跨语言的，且比关键词强得多
	//    （实测 pro 档：开英文关键词 33/50/58，关掉 44/52/54；口径见 bench-tuning §62）。
	//    所以它是 base 档的跨语言兜底，不是 pro 的增强。
	if !store.IsEnglishQuery(norm) || isIdentifierQuery(query) || tier.UsableIn(r.tier(), "vector-embed") {
		wEn = 0
	}
	// 模板问是用户显式跑 `mnemo synth rules` 才有的：没这行数据就整条路跳过，
	// 这样"默认 0.2"不会给没建模板问的库带来延迟，也没有任何行为变化。
	if wTmpl != 0 && !r.hasTemplateRows(ctx) {
		wTmpl = 0
	}
	// 只有"像人话"的查询才走合成问路：随机串（zzq123不存在的词）会被 bigramOR 拆出
	// 「存在」「在的」这类高频块，导致 nohit 假阳性。实测：不加这个门 hit@8 +7 但假阳性 50/50。
	if (wModel == 0 && wTmpl == 0 && wEn == 0) || norm == "" || !r.synthEligible(norm) {
		return out, nil
	}
	k := envFloat("MNEMO_RRF_K", rrfK)
	type laneSQL struct {
		sql string
		arg string
		w   float64
	}
	var lanes []laneSQL
	for _, src := range []struct {
		cond string
		w    float64
	}{
		{`q.source NOT IN ('template', 'doc2query-en')`, wModel},
		{`q.source = 'doc2query-en'`, wEn},
		{`q.source = 'template'`, wTmpl},
	} {
		if src.w == 0 {
			continue
		}
		if a := wordQueryJoin(norm, false); a != "" {
			lanes = append(lanes, laneSQL{`SELECT q.session_id FROM session_queries_fts f
				JOIN session_queries q ON q.id = f.rowid
				WHERE f.session_queries_fts MATCH ?1 AND ` + src.cond + ` ORDER BY f.rank LIMIT 200`, a, src.w})
		}
		if a := bigramOR(norm); a != "" {
			lanes = append(lanes, laneSQL{`SELECT q.session_id FROM session_queries_cjk f
				JOIN session_queries q ON q.id = f.rowid
				WHERE f.session_queries_cjk MATCH ?1 AND ` + src.cond + ` ORDER BY f.rank LIMIT 200`, a, src.w})
		}
	}
	for _, ln := range lanes {
		rows, err := r.db.R().QueryContext(ctx, ln.sql, ln.arg)
		if err != nil {
			continue // 表不存在（老库未迁移）就当没这一路
		}
		rank := 0
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				rows.Close()
				return nil, err
			}
			rank++
			out[sid] += ln.w / (k + float64(rank))
		}
		rows.Close()
	}
	return out, nil
}

// hasTemplateRows 库里是否存在规则合成问（进程内只查一次）。
func (r *Recaller) hasTemplateRows(ctx context.Context) bool {
	r.tmplOnce.Do(func() {
		var one int
		err := r.db.R().QueryRowContext(ctx, `SELECT 1 FROM session_queries WHERE source = 'template' LIMIT 1`).Scan(&one)
		r.tmplHas = err == nil && one == 1
	})
	return r.tmplHas
}

// domainPack 懒加载域包（meta.domain > MNEMO_DOMAIN > 默认）。
//
// 域包坏了不能静默：回退默认包（zh-coding），让召回继续 —— 与 extract 的处理一致。
func (r *Recaller) domainPack() domain.Pack {
	r.packOnce.Do(func() {
		name := ""
		if v, err := r.db.MetaGet("domain"); err == nil {
			name = v
		}
		p, err := domain.Load(domain.Resolve("", name))
		if err != nil {
			p, _ = domain.Load(domain.DefaultName)
		}
		if p != nil {
			r.pack = *p
		}
	})
	return r.pack
}

// isIdentifierQuery 查询是不是"精确标识符型"（路径 / 报错行 / 命令行 / 文件:行号）。
//
// 与向量路共用 `rank.SkipDeep` 的同一套形状判定：这类查询的答案是**逐字命中**，
// 英文关键词通道（source='doc2query-en'）对它们只有噪声 —— 实测不加这道门时
// needles 669→664、xling 67→65（英文关键词抢走了精确匹配的名次）。
func isIdentifierQuery(q string) bool {
	skip, _ := rank.SkipDeep(q)
	return skip
}

// synthEligible 判断查询是否像一句真实提问（默认 ≥6 个汉字或 ≥2 个 ASCII 词，
// 阈值来自域包的 synth.minTokens / synth.minWords —— 换语言时"汉字数"没有意义）。
func (r *Recaller) synthEligible(norm string) bool { return r.synthEligibleRelaxed(norm, false) }

// synthEligibleRelaxed relaxed=true 时额外认"中英混排短问句"（见 Options.RelaxedNoteGate）。
func (r *Recaller) synthEligibleRelaxed(norm string, relaxed bool) bool {
	minCJK, minWords := 6, 2
	if p := r.domainPack(); p.Synth.MinTokens > 0 || p.Synth.MinWords > 0 {
		if p.Synth.MinTokens > 0 {
			minCJK = p.Synth.MinTokens
		}
		if p.Synth.MinWords > 0 {
			minWords = p.Synth.MinWords
		}
	}
	if synthEligible(norm, minCJK, minWords) {
		return true
	}
	return relaxed && envInt("MNEMO_NOTE_GATE_MIXED", 1) == 1 && synthEligibleMixed(norm)
}

// synthEligibleMixed 中英混排短问句：≥2 个汉字 + ≥1 个"像词"的英文 token。
func synthEligibleMixed(norm string) bool {
	cjk, wordLike := 0, 0
	var cur []rune
	flush := func() {
		if len(cur) >= 3 && isWordLikeToken(string(cur)) {
			wordLike++
		}
		cur = cur[:0]
	}
	for _, r := range norm {
		if store.IsCJK(r) {
			flush()
			cjk++
			continue
		}
		if r == ' ' {
			flush()
			continue
		}
		cur = append(cur, r)
	}
	flush()
	return cjk >= 2 && wordLike >= 1
}

// synthEligible 纯函数版本（测试与包内无 Recaller 的调用点用）。
//
// 2026-12-01 起多认一种形状：**中英混排的短问句**（`为什么 contextdb 退役` = 5 汉字 + 1 英文词）。
// 老判据只数汉字，于是这类"显然是人话"的查询被整条笔记路挡在门外 —— 实测同一个问题：
// `MNEMO_NOTE_GATE=0` 时 note:12 / note:131 / note:452 都进候选，开着时**一条都没有**。
// 新判据要求"像词的英文 token"（全字母、≥3 字符、不含数字），所以随机串
// （`zzq4d65822107fcfd52不存在的词`）依然被挡住 —— 那正是当初加这道闸要防的东西。
func synthEligible(norm string, minCJK, minWords int) bool {
	cjk, words, wordLike := 0, 0, 0
	var cur []rune
	flush := func() {
		if len(cur) >= 3 {
			words++
			if isWordLikeToken(string(cur)) {
				wordLike++
			}
		}
		cur = cur[:0]
	}
	for _, r := range norm {
		if store.IsCJK(r) {
			flush()
			cjk++
			continue
		}
		if r == ' ' {
			flush()
			continue
		}
		cur = append(cur, r)
	}
	flush()
	if cjk >= minCJK || words >= minWords {
		return true
	}
	// 中英混排短问句：至少 2 个汉字 + 1 个英文词（`为什么 contextdb 退役`）。
	// 为什么要求 ≥2 汉字：单个汉字（`看 a.go`）说明不了"这是自然语言提问"。
	return false
}

// isWordLikeToken 英文 token 是否"像词"（全字母、不含数字）。
//
// 判据刻意不含下划线/连字符：`events_cjk` 这类标识符在笔记正文里也会出现，
// 但它们同样不像"随机串"；真正要挡的是 `zzq4d65822107fcfd52` 这种字母数字混合的校验串。
func isWordLikeToken(t string) bool {
	letters := 0
	for _, r := range t {
		switch {
		case r >= '0' && r <= '9':
			return false
		case r == '_' || r == '-' || r == '.':
			continue
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			letters++
		default:
			return false
		}
	}
	return letters >= 3
}

// bigramOR 查询的 bigram 逐 token 加引号、OR 连接，靠 bm25 名次决定谁在前。
// 为什么不用整串短语或 AND：合成问比查询长得多，短语要求顺序连续、AND 要求每个 bigram 都在
// （「整个环境搬到另一台电脑」里的"境搬"在合成问里不存在），两者都会 0 命中；
// OR + 排名是 FTS 的原生用法。
func bigramOR(norm string) string {
	var parts []string
	seen := map[string]bool{}
	for _, t := range strings.Fields(norm) {
		for _, bg := range strings.Fields(store.Bigrams(t)) {
			if seen[bg] {
				continue
			}
			seen[bg] = true
			parts = append(parts, phraseQuery(bg))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	if len(parts) > 16 { // 长查询截断，控制 postings 合并成本
		parts = parts[:16]
	}
	return strings.Join(parts, " OR ")
}

// titleHits 查标题里包含查询词的会话（只有几百到几千行，直接扫；不进 FTS）。
func (r *Recaller) titleHits(ctx context.Context, norm string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	q := strings.TrimSpace(norm)
	if q == "" {
		return out, nil
	}
	rows, err := r.db.R().QueryContext(ctx,
		`SELECT id FROM sessions WHERE deleted_at IS NULL AND instr(lower(COALESCE(title,'')), ?1) > 0 LIMIT 200`, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// lane 一路候选查询。有 excludeSince 时多带一个参数 ?3。
type lane struct {
	name string
	sql  string
	arg  string
	ok   bool
	// limit 每路候选条数（0 = candLimit）。OR 兜底轮要更深：它没有 bm25 排序，
	// LIMIT 200 等于"随机截断"，实测 gold 会整条掉在候选之外（20 条漏召里 19 条连 top30 都没有）。
	limit int
	// args 构造这条 lane 的绑定参数（nil = 默认 arg/limit/[excludeSince]）。
	// 只有子串路需要它：它要额外绑"精确校验"的原始短语（见 trgmCandidateSQL）。
	args func(match string, limit int, excludeSince int64) []any
}

// mkLane 普通 lane（参数就是 MATCH 串 + 条数 [+ 时间过滤]）。
func mkLane(name, sqlText, arg string, ok bool) lane {
	return lane{name: name, sql: sqlText, arg: arg, ok: ok}
}

// mkTrgm 子串路 lane：多绑一组"必须逐字出现"的短语（instr 校验用），顺序见 trgmCandidateSQL。
func mkTrgm(sqlText, arg string, ok bool, exact []string) lane {
	return lane{name: "trgm", sql: sqlText, arg: arg, ok: ok,
		args: func(match string, limit int, excludeSince int64) []any {
			out := []any{match, limit, excludeSince}
			for _, e := range exact {
				out = append(out, e)
			}
			return out
		}}
}

// mkTrgmCount 会话聚合版子串路（同参数顺序）。
func mkTrgmCount(sqlText, arg string, ok bool, exact []string) lane {
	ln := mkTrgm(sqlText, arg, ok, exact)
	ln.name = "trgm_cnt"
	return ln
}

func buildLanes(norm, bigram string, or bool, excludeSince int64, hasTrgm bool) []lane {
	if or {
		terms := orTerms(norm)
		var ftsParts, cjkParts, trgmParts []string
		for _, t := range terms {
			ftsParts = append(ftsParts, phraseQuery(t))
			if b := store.Bigrams(t); b != "" {
				cjkParts = append(cjkParts, phraseQuery(b))
			}

		}
		orJoin := strings.Join
		_ = trgmParts // 子串路的查询形态换成了"三元组 AND + instr"，见 trgmAndQuery
		trgmMatch, trgmExact := trgmAndQuery(norm, true)

		// OR 兜底轮的候选要更深、还要有"每会话命中词数"这一路：
		// 这一轮不做 bm25 排序，LIMIT 小 = 随机截断（实测 19/20 条漏召的 gold 连 top30 都没进）；
		// 而 fts_cnt/trgm_cnt 是按「该会话命中多少条」排的，天然近似"覆盖度"，正好对上这一轮的判据。
		deep := envInt("MNEMO_OR_CAND", 800)
		orLanes := []lane{
			mkLane("fts", laneSQL("events_fts", false, excludeSince), orJoin(ftsParts, " OR "), len(ftsParts) > 0),
			mkLane("cjk", laneSQL("events_cjk", false, excludeSince), orJoin(cjkParts, " OR "), len(cjkParts) > 0),
			mkTrgm(trgmCandidateSQL(len(trgmExact), true), trgmMatch,
				trgmOnFor(norm, hasTrgm) && len(trgmExact) > 0, trgmExact),
		}
		// 会话聚合路按「该会话命中多少条」排序，天生对上这一轮的覆盖度判据；但它要 GROUP BY
		// 整个命中集，在 80k 事件的真库上代价高（实测 p50 400ms），只有靠开关留着。
		if envInt("MNEMO_OR_CNT", 0) == 1 {
			orLanes = append(orLanes,
				mkLane("fts_cnt", countLaneSQL("events_fts", excludeSince), orJoin(ftsParts, " OR "), len(ftsParts) > 0),
				mkTrgmCount(trgmCountSQL(len(trgmExact), true), trgmMatch,
					trgmOnFor(norm, hasTrgm) && len(trgmExact) > 0, trgmExact),
			)
		}
		for i := range orLanes {
			orLanes[i].limit = deep
		}
		return orLanes
	}
	// 排序只在 AND 轮做：AND 已经把候选压窄，bm25 排序很便宜；
	// OR 轮是召回兜底，命中集极大（实测 `"把" OR "agent" OR …` 排序要 100ms），排序收益为零。
	rank := func(on bool) bool { return on && !or }
	// 会话聚合路：与主路并行，按「本会话多少条事件命中」排序（每会话一条代表事件）。
	// 主路是"每路 bm25 前 200 条事件"，长会话里的弱命中会被整段截掉 —— 实测 "索引"
	// 有个会话 29 条命中却完全不在候选里。这一路专治"主题型"查询（一个词散在很多条事件里）。
	// MNEMO_LANE_COUNT：0 关、1 三路都加、2 只加中文 bigram 那一路（其余两路与它高度重叠）。
	cntMode := laneCountMode()
	cntAll := func(on bool) bool { return on && !or && cntMode == 1 }
	cntCJK := func(on bool) bool { return on && !or && cntMode >= 1 }
	// MNEMO_LANE_TRGM=0 关掉子串路（消融用：它占库里 32% 的存储，净收益从没量过）。
	// 饥饿门（只在候选少时查子串路）没做：它省的是 p50 的 5~8 ms，而 trgm 的成本大头是
	// 316 MB 存储（见 docs/bench-tuning.md §46）—— 门控一个字节都省不下来，还要把
	// Recall 拆成两轮跑。要降成本只能改索引形态，别用门控糊。
	trgmOn := envInt("MNEMO_LANE_TRGM", 1) == 1 && hasTrgm
	trgmOK := func(s string) bool { return trgmOn && utf8.RuneCountInString(s) >= 3 }
	// 子串路的查询形态（见 trgmAndQuery 的注释）：三元组 AND + instr 精确校验。
	// 索引是 detail=column（不存位置 → 不能做短语查询），换来 96 MB 的空间。
	trgmMatch, trgmExact := trgmAndQuery(norm, or)
	trgmSQL := trgmCandidateSQL(len(trgmExact), or)
	trgmCntSQL := trgmCountSQL(len(trgmExact), or)
	if excludeSince > 0 {
		return []lane{
			mkLane("fts", candidateSQLFiltered("events_fts", rank(true)), wordQueryJoin(norm, or), norm != ""),
			mkLane("cjk", candidateSQLFiltered("events_cjk", rank(true)), cjkTermsQuery(norm, or), bigram != ""),
			mkTrgm(trgmSQL, trgmMatch, trgmOK(norm) && len(trgmExact) > 0, trgmExact),
			mkLane("fts_cnt", countLaneSQL("events_fts", excludeSince), wordQueryJoin(norm, or), cntAll(norm != "")),
			mkLane("cjk_cnt", countLaneSQL("events_cjk", excludeSince), cjkTermsQuery(norm, or), cntCJK(bigram != "")),
			mkTrgmCount(trgmCntSQL, trgmMatch, cntAll(trgmOK(norm)) && len(trgmExact) > 0, trgmExact),
		}
	}
	return []lane{
		mkLane("fts", unorderedOrRanked("events_fts", rank(true)), wordQueryJoin(norm, or), norm != ""),
		mkLane("cjk", unorderedOrRanked("events_cjk", rank(true)), cjkTermsQuery(norm, or), bigram != ""),
		// trgm 是子串兜底路，内部顺序不影响结果（RRF 只认名次），却要付全命中集 bm25 排序的代价：
		// 实测 "agent" 这类常见词 ORDER BY rank 要 128ms，去掉后 2ms。
		mkTrgm(trgmSQL, trgmMatch, trgmOK(norm) && len(trgmExact) > 0, trgmExact),
		mkLane("fts_cnt", countLaneSQL("events_fts", 0), wordQueryJoin(norm, or), cntAll(norm != "")),
		mkLane("cjk_cnt", countLaneSQL("events_cjk", 0), cjkTermsQuery(norm, or), cntCJK(bigram != "")),
		mkTrgmCount(trgmCntSQL, trgmMatch, cntAll(trgmOK(norm)) && len(trgmExact) > 0, trgmExact),
	}
}

// laneCountMode 会话聚合路的强度：0 关 / 1 三路都加 / 2 只加中文 bigram 那一路。
func laneCountMode() int { return envInt("MNEMO_LANE_COUNT", 1) }

// trgmOnFor 子串路开关（MNEMO_LANE_TRGM=0 只用于消融；短查询走不了 trigram）。
// 库被瘦身（没有 events_trgm）时这路直接关掉：发出去也是必败查询。
func trgmOnFor(norm string, hasTrgm bool) bool {
	if !hasTrgm {
		return false
	}
	return envInt("MNEMO_LANE_TRGM", 1) == 1 && utf8.RuneCountInString(norm) >= 3
}

// trgmCandidateSQL 子串路的候选查询。
//
// 索引是 `detail=column`（不存位置列表 → **不支持短语查询**），换来 ~96 MB 空间。
// 所以查询改成：
//   - `?1`：整条查询的"三元组 AND"（一个词拆成它的全部 3 字窗口，空格=隐式 AND）；
//   - `?4…`：原始词（顺序与 trgmAndQuery 返回的 exact 一致），用 `instr()` 做**逐字**校验。
//     三元组只是"必须都出现过"（可能是超集），instr 才是真正的子串判断。
//
// `?2` 条数、`?3` 会话时间过滤（0 = 不过滤）。实测同一批 needle 上命中数与短语查询完全一致，
// 而 10 条查询总耗时 90.6 ms → 43.1 ms（见 docs/bench-tuning.md §66.2）。
func trgmCandidateSQL(nExact int, anyOf bool) string {
	return `SELECT e.id FROM events_trgm f
		JOIN events e ON e.rowid = f.rowid
		JOIN sessions s ON s.id = e.session_id
		WHERE f.events_trgm MATCH ?1 AND (?3 = 0 OR s.started_at < ?3)
		  AND ` + instrChain(nExact, anyOf, "e.text_norm") + `
		LIMIT ?2`
}

// trgmCountSQL 会话聚合版（每会话一条代表事件，按命中条数排）。
func trgmCountSQL(nExact int, anyOf bool) string {
	return `SELECT e.id FROM events_trgm f
		JOIN events e ON e.rowid = f.rowid
		JOIN sessions s ON s.id = e.session_id
		WHERE f.events_trgm MATCH ?1 AND (?3 = 0 OR s.started_at < ?3)
		  AND ` + instrChain(nExact, anyOf, "e.text_norm") + `
		GROUP BY e.session_id ORDER BY COUNT(*) DESC LIMIT ?2`
}

// instrChain 生成 `instr(col, ?4) > 0` 的 AND/OR 链（?4 起，与绑定顺序一致）。
func instrChain(n int, anyOf bool, col string) string {
	if n <= 0 {
		return "1 = 1"
	}
	join := " AND "
	if anyOf {
		join = " OR "
	}
	parts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		parts = append(parts, fmt.Sprintf("instr(%s, ?%d) > 0", col, 4+i))
	}
	return "(" + strings.Join(parts, join) + ")"
}

// countLaneSQL 会话聚合候选：GROUP BY 会话取 COUNT(*) 排序，每会话返回一条代表事件。
// 只取 ?1（MATCH 参数）/?2（条数）/?3（时间过滤），与主路 runLanes 的参数顺序一致。
func countLaneSQL(table string, excludeSince int64) string {
	if excludeSince > 0 {
		return `SELECT e.id FROM ` + table + ` f
			JOIN events e ON e.id = f.rowid
			JOIN sessions s ON s.id = e.session_id
			WHERE f.` + table + ` MATCH ?1 AND s.started_at < ?3
			GROUP BY e.session_id ORDER BY COUNT(*) DESC LIMIT ?2`
	}
	return `SELECT e.id FROM ` + table + ` f JOIN events e ON e.id = f.rowid
		WHERE f.` + table + ` MATCH ?1
		GROUP BY e.session_id ORDER BY COUNT(*) DESC LIMIT ?2`
}

// laneSQL 按是否过滤/排序给候选 SQL。
func laneSQL(table string, ranked bool, excludeSince int64) string {
	if excludeSince > 0 {
		return candidateSQLFiltered(table, ranked)
	}
	return unorderedOrRanked(table, ranked)
}

// unorderedOrRanked 生成候选 SQL：ranked=true 带 ORDER BY rank，否则按索引自然序取前 N。
func unorderedOrRanked(table string, ranked bool) string {
	if ranked {
		return `SELECT rowid FROM ` + table + ` WHERE ` + table + ` MATCH ?1 ORDER BY rank LIMIT ?2`
	}
	return `SELECT rowid FROM ` + table + ` WHERE ` + table + ` MATCH ?1 LIMIT ?2`
}

// candidateSQLFiltered 带会话时间过滤的候选查询（FTS 表必须用别名参与 MATCH）。
func candidateSQLFiltered(table string, orderByRank bool) string {
	order := ""
	if orderByRank {
		order = " ORDER BY f.rank"
	}
	return `SELECT e.id FROM ` + table + ` f
		JOIN events e ON e.rowid = f.rowid
		JOIN sessions s ON s.id = e.session_id
		WHERE f.` + table + ` MATCH ?1 AND s.started_at < ?3` + order + ` LIMIT ?2`
}

func (r *Recaller) runLanes(ctx context.Context, lanes []lane, excludeSince int64) ([][]int64, []error) {
	results := make([][]int64, len(lanes))
	errs := make([]error, len(lanes))
	var wg sync.WaitGroup
	for i, ln := range lanes {
		if !ln.ok || ln.arg == "" {
			continue
		}
		wg.Add(1)
		go func(i int, one lane) {
			defer wg.Done()
			lim := one.limit
			if lim <= 0 {
				lim = candLimit
			}
			args := laneArgs(one, lim, excludeSince)
			rows, err := r.db.R().QueryContext(ctx, one.sql, args...)
			if err != nil {
				errs[i] = err
				return
			}
			defer rows.Close()
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					errs[i] = err
					return
				}
				results[i] = append(results[i], id)
			}
			errs[i] = rows.Err()
		}(i, ln)
	}
	wg.Wait()
	return results, errs
}

// evMeta 候选事件的最小元信息（打分加先验用）。
type evMeta struct {
	sessionID string
	path      string
	role      string
	kind      string
	ts        int64 // 事件时间（近因先验用；比会话 started_at 更贴近"这句话是什么时候说的"）
}

// sessionOf 事件 id → 会话 id 与路径/角色（一次批量查询，不额外开第二轮）。
// metaOf 批量取事件元信息（只取列，不取文本）。
func (r *Recaller) metaOf(ctx context.Context, ids []int64) (map[int64]evMeta, error) {
	out := make(map[int64]evMeta, len(ids))
	const chunk = 400
	for start := 0; start < len(ids); start += chunk {
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		part := ids[start:end]
		q := fmt.Sprintf(`SELECT id, session_id, COALESCE(path,''), role, kind, ts FROM events WHERE id IN (%s)`, placeholders(len(part)))
		rows, err := r.db.R().QueryContext(ctx, q, toAny(part)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var m evMeta
			if err := rows.Scan(&id, &m.sessionID, &m.path, &m.role, &m.kind, &m.ts); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = m
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// hydrate 取会话元信息 + 代表事件的切片（文本由 SQL 侧 substr 截断）。
// filterSidsAsOf 在按 Limit 截断之前剔掉 as-of 时刻之后才出现的候选。
//
// 口径与 temporal.go 的 filterAsOf 一致（会话按 started_at、笔记按 created_at；
// 页/文档伪会话保持原样），区别只在作用点：候选层先滤，末尾的 filterAsOf 留作兜底
// （家族/页扩展补进来的也会被它拦下）。查询失败时不在这里丢候选（交给末尾兜底），
// 宁可漏滤也不误删。
func (r *Recaller) filterSidsAsOf(ctx context.Context, sids []string, at int64) []string {
	if at <= 0 || len(sids) == 0 {
		return sids
	}
	var real []string
	for _, sid := range sids {
		if noteID(sid) == 0 && !isPseudoID(sid) {
			real = append(real, sid)
		}
	}
	started := map[string]int64{}
	if len(real) > 0 {
		q := fmt.Sprintf(`SELECT id, started_at FROM sessions WHERE id IN (%s)`, placeholders(len(real)))
		rows, err := r.db.R().QueryContext(ctx, q, toAnyStrings(real)...)
		if err == nil {
			for rows.Next() {
				var sid string
				var ts int64
				if rows.Scan(&sid, &ts) == nil {
					started[sid] = ts
				}
			}
			rows.Close()
		}
	}
	kept := sids[:0]
	for _, sid := range sids {
		if id := noteID(sid); id > 0 {
			if n, err := r.db.NoteByID(id); err == nil && n != nil && n.CreatedAt > at {
				continue
			}
			kept = append(kept, sid)
			continue
		}
		if isPseudoID(sid) {
			kept = append(kept, sid)
			continue
		}
		if ts, ok := started[sid]; ok && ts > at {
			continue
		}
		kept = append(kept, sid)
	}
	return kept
}

func (r *Recaller) hydrate(ctx context.Context, sids []string, best map[string]int64, snippet int, query string) ([]Hit, error) {
	if len(sids) == 0 {
		return nil, nil
	}
	// 笔记是伪会话（note:<id>，没有 sessions/events 行）：先单独补，剩下的才走事件那一套。
	var evSids []string
	var noteIDs []int64
	var pageIDs []int64
	var docIDs []int64
	for _, sid := range sids {
		if id := docID(sid); id != 0 {
			docIDs = append(docIDs, id)
			continue
		}
		if id := pageID(sid); id != 0 {
			pageIDs = append(pageIDs, id)
			continue
		}
		if id := noteID(sid); id != 0 {
			noteIDs = append(noteIDs, id)
			continue
		}
		evSids = append(evSids, sid)
	}
	noteRows, err := r.hydrateNotes(ctx, noteIDs, snippet)
	if err != nil {
		return nil, err
	}
	pageRows, err := r.hydratePages(ctx, pageIDs, snippet)
	if err != nil {
		return nil, err
	}
	for k, v := range pageRows {
		noteRows[k] = v // 两种伪会话共用一张"非事件"表，最后按 all 的次序输出
	}
	docRows, err := r.hydrateDocs(ctx, docIDs, snippet)
	if err != nil {
		return nil, err
	}
	for k, v := range docRows {
		noteRows[k] = v
	}
	all := sids // 原始次序（含笔记/页伪会话，最终按它输出）
	sids = evSids
	if len(sids) == 0 {
		return orderedHits(all, noteRows, nil), nil
	}
	// 会话元信息
	//
	// deleted_at IS NULL：`mnemo forget session` 的软删就靠这条过滤生效 —— 事件仍能被
	// FTS 命中，但取不到元信息就会在下面被丢弃。
	meta := map[string]Hit{}
	q := fmt.Sprintf(`SELECT id, COALESCE(project,''), COALESCE(title,''), started_at FROM sessions
		WHERE id IN (%s) AND deleted_at IS NULL`, placeholders(len(sids)))
	rows, err := r.db.R().QueryContext(ctx, q, toAnyStrings(sids)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.SessionID, &h.Project, &h.Title, &h.StartedAt); err != nil {
			rows.Close()
			return nil, err
		}
		h.SourceSession = h.SessionID // 会话命中的来源会话就是它自己
		meta[h.SessionID] = h
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}

	// 只有合成问命中的会话没有事件 id：按最靠前的轮次补一个代表事件
	var missing []string
	for _, sid := range sids {
		if best[sid] == 0 {
			missing = append(missing, sid)
		}
	}
	if len(missing) > 0 {
		q := fmt.Sprintf(`SELECT session_id, MIN(id) FROM events WHERE session_id IN (%s) GROUP BY session_id`,
			placeholders(len(missing)))
		rows, err := r.db.R().QueryContext(ctx, q, toAnyStrings(missing)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sid string
			var id int64
			if err := rows.Scan(&sid, &id); err != nil {
				rows.Close()
				return nil, err
			}
			best[sid] = id
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}

	// 代表事件切片
	evIDs := make([]int64, 0, len(sids))
	for _, sid := range sids {
		if id, ok := best[sid]; ok && id != 0 {
			evIDs = append(evIDs, id)
		}
	}
	evMap := map[int64]EventHit{}
	if len(evIDs) > 0 {
		q := fmt.Sprintf(`SELECT id, turn_idx, role, kind, COALESCE(tool_name,''),
			CAST(substr(CAST(text AS BLOB),1,%d) AS TEXT) FROM events WHERE id IN (%s)`,
			snippet, placeholders(len(evIDs)))
		rows, err := r.db.R().QueryContext(ctx, q, toAny(evIDs)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var e EventHit
			if err := rows.Scan(&e.EventID, &e.TurnIdx, &e.Role, &e.Kind, &e.Tool, &e.Text); err != nil {
				rows.Close()
				return nil, err
			}
			e.Text = trimBrokenTail(e.Text)
			evMap[e.EventID] = e
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}

	// 代表事件如果是工具调用 JSON，换一条同会话里含查询词的可读事件。
	// 为什么必须换：命中会话经常是"跑了一段脚本"的会话，代表事件就是那段 bash 的
	// JSON 命令——注入给人或评委模型看都是一屏乱码（实测评委直接判 0：
	// "输出为系统内部测试脚本及调试日志"）。排名没错，展示错了。
	readableInto(ctx, r.db, query, evMap, best, snippet)

	out := make([]Hit, 0, len(all))
	for _, sid := range all {
		if h, ok := noteRows[sid]; ok { // 笔记命中（伪会话，不查 sessions/events）
			out = append(out, h)
			continue
		}
		h, ok := meta[sid]
		if !ok {
			continue // 会话被 tombstone 删掉
		}
		h.Event = evMap[best[sid]]
		out = append(out, h)
	}
	return out, nil
}

// orderedHits 按既有次序拼结果：笔记命中直接从 notes 里取，其余从事件侧取。
// （笔记与事件会话合在一个分组里竞争排名，所以不能分两批各自追加。）
func orderedHits(sids []string, notes, meta map[string]Hit) []Hit {
	out := make([]Hit, 0, len(sids))
	for _, sid := range sids {
		if h, ok := notes[sid]; ok {
			out = append(out, h)
			continue
		}
		if h, ok := meta[sid]; ok {
			out = append(out, h)
		}
	}
	return out
}

// excludedPrefix 会话 id 是否命中排除前缀（评测用；大小写不敏感）。
func excludedPrefix(sid string, excludes []string) bool {
	s := strings.ToLower(sid)
	for _, e := range excludes {
		if e != "" && strings.HasPrefix(s, strings.ToLower(e)) {
			return true
		}
	}
	return false
}

// readableInto 把"代表事件是不可读 blob"的会话换成同会话里的可读事件（原地改 evMap/best）。
//
// 三条约束：只在真的像工具调用 JSON 时才查（普通会话零开销）；每次最多查 8 行且
// 用 session_id 索引（不扫全表）；换出来的必须含查询词，否则宁可留着原事件。
func readableInto(ctx context.Context, db *store.DB, query string, evMap map[int64]EventHit, best map[string]int64, snippet int) {
	if query == "" {
		return
	}
	needle := longestNeedle(query)
	if needle == "" {
		return
	}
	for sid, eid := range best {
		e, ok := evMap[eid]
		if !ok || !looksLikeBlob(e.Text) {
			continue
		}
		q := `SELECT id, turn_idx, role, kind, COALESCE(tool_name,''),
			CAST(substr(CAST(text AS BLOB),1,?) AS TEXT)
			FROM events
			WHERE session_id = ? AND text LIKE ? ESCAPE '\'
			ORDER BY id LIMIT 8`
		rows, err := db.R().QueryContext(ctx, q, snippet, sid, "%"+needle+"%")
		if err != nil {
			continue
		}
		var picked *EventHit
		for rows.Next() {
			var c EventHit
			if err := rows.Scan(&c.EventID, &c.TurnIdx, &c.Role, &c.Kind, &c.Tool, &c.Text); err != nil {
				break
			}
			c.Text = trimBrokenTail(c.Text)
			if looksLikeBlob(c.Text) || len([]rune(c.Text)) < 40 {
				continue
			}
			picked = &c
			break
		}
		rows.Close()
		if picked != nil {
			delete(evMap, eid)
			evMap[picked.EventID] = *picked
			best[sid] = picked.EventID
		}
	}
}

// looksLikeBlob 判断正文是不是工具调用/脚本 JSON（这类文本给人看是乱码）。
//
// 判据已收到 internal/payload（同一问题原来在 retrieve/extract 各写一遍）。
// 这里**只认 JSON 系**，不把 diff/CSV/代码行算进来：那些虽然"不是散文"，
// 但作为召回片段往往正是用户要看的（命令行、报错栈），换掉反而更差。
func looksLikeBlob(s string) bool {
	switch payload.Looks(s) {
	case payload.JSON, payload.JSONL:
		return true
	}
	return false
}

// longestNeedle 取查询里最长的一个词（≥2 字符）当 LIKE 的针。
//
// 为什么要"最长"：短词（中文两字词）在会话里到处都是，筛出来的还是噪声；
// 最长词最可能是这个话题的专名。
func longestNeedle(query string) string {
	best := ""
	for _, f := range strings.FieldsFunc(store.Normalize(query), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == ',' || r == '，' || r == '。'
	}) {
		if len([]rune(f)) >= 2 && len([]rune(f)) > len([]rune(best)) {
			best = f
		}
	}
	return strings.ReplaceAll(strings.ReplaceAll(best, "%", ""), "_", "")
}

// trimBrokenTail 去掉按字节截断后末尾半个字符（SQLite 侧按 BLOB 切，可能切断 UTF-8）。
func trimBrokenTail(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if r != utf8.RuneError || size > 1 {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func toAny(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

func toAnyStrings(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// longCJKQuery 是否是"一整句中文"（无空格且 ≥8 个汉字）。
// 短查询（含随机串）不做 2 字块兜底，否则会返回一堆无关命中，把 no_hits 变成噪声。
func longCJKQuery(norm string) bool {
	cjk := 0
	for _, r := range norm {
		if store.IsCJK(r) {
			cjk++
		}
	}
	return cjk >= 8
}

// lexicalRows 词法轮的总行数（fts + cjk + trgm 三条主路之和）。
// 等于 0 说明这批查询词一个都没命中，才轮到 OR 兜底。
func lexicalRows(results [][]int64) int {
	n := 0
	for _, r := range results {
		n += len(r)
	}
	return n
}

// orStopwords 英文虚词表：只用于「这句话是不是真的一问」的判定，不进检索式。
var orStopwords = map[string]bool{
	"what": true, "which": true, "who": true, "when": true, "where": true, "why": true, "how": true,
	"did": true, "do": true, "does": true, "was": true, "were": true, "is": true, "are": true,
	"the": true, "a": true, "an": true, "i": true, "me": true, "my": true, "we": true, "our": true,
	"you": true, "your": true, "it": true, "its": true, "he": true, "she": true, "they": true,
	"of": true, "to": true, "in": true, "on": true, "at": true, "for": true, "with": true,
	"and": true, "or": true, "but": true, "if": true, "then": true, "that": true, "this": true,
	"from": true, "by": true, "about": true, "as": true, "not": true, "no": true, "yes": true,
	"have": true, "has": true, "had": true, "be": true, "been": true, "can": true, "could": true,
	"would": true, "should": true, "there": true, "their": true, "them": true, "us": true,
}

// orFallbackOK 判断「AND 全空时该不该退回 OR 兜底」。
//
// 为什么要有英文分支（2026-11-29）：兜底原只在「≥8 汉字」触发，英文自然问句
// （"What car issue did I first report?"）逐词 AND 必然 0 命中 → 候选为空、召回空转。
// LongMemEval-S 实测：base 档原句 59/60 题候选数 = 0（命中即第 1 名，排名算法没被考到）。
//
// 为什么不按「词数够就兜底」：兜底命中集极大，假阳性是最贵的错误（注入错的记忆比不注入更糟）。
// 所以要求：① ≥4 个词（"error code" 这类两词查询不兜底）② ≥2 个非虚词
// ③ 不含标识符/代码形状字符（`/ \ _ = ( ) $` 这些要的是逐字命中，OR 只带噪声）。
// 只在 AND 全空时调用，正常查询的行为一位不变；`MNEMO_OR_FALLBACK_EN=0` 可整条关掉。
func orFallbackOK(norm string) bool {
	if len(orTerms(norm)) < 2 {
		return false
	}
	if longCJKQuery(norm) {
		return true
	}
	if envInt("MNEMO_OR_FALLBACK_EN", 1) == 0 {
		return false
	}
	if strings.ContainsAny(norm, "/\\_=()$[]{}<>|;") {
		return false
	}
	words := strings.Fields(norm)
	if len(words) < envInt("MNEMO_OR_MIN_WORDS", 4) {
		return false
	}
	content := 0
	for _, w := range words {
		if len(w) >= 2 && !orStopwords[strings.ToLower(w)] {
			content++
		}
	}
	return content >= 2
}

// orTerms 兜底轮的检索词：先按空格切；中文长句（无空格）按不重叠的 2 字块切。
func orTerms(norm string) []string {
	fields := strings.Fields(norm)
	if len(fields) > 1 {
		return fields
	}
	var out []string
	var run []rune
	flush := func() {
		for i := 0; i+2 <= len(run); i += 2 {
			out = append(out, string(run[i:i+2]))
		}
		if len(run)%2 == 1 && len(run) >= 3 {
			out[len(out)-1] = string(run[len(run)-3:])
		}
		run = run[:0]
	}
	for _, r := range norm { // 直接迭代字符串：Go 已按 rune 解码，别再分配一份 []rune
		if store.IsCJK(r) {
			run = append(run, r)
			continue
		}
		flush()
		if r != ' ' {
			// ASCII 片段保持原样（长度在下面过滤）
			out = append(out, "")
		}
	}
	flush()
	var clean []string
	for _, t := range out {
		if utf8.RuneCountInString(strings.TrimSpace(t)) >= 2 {
			clean = append(clean, t)
		}
	}
	// 纯 ASCII 的单词：上面被跳过，这里补回来
	if len(clean) == 0 {
		for _, f := range fields {
			if utf8.RuneCountInString(f) >= 2 {
				clean = append(clean, f)
			}
		}
	}
	return clean
}

// wordQueryJoin 把查询切成整词逐词加引号（规避 FTS5 语法字符），词间 AND 或 OR。
//
// 实测（2026-11-23）：额外加"把标识符拆成子词的 OR 分支"（host_usage_stats → host usage stats）
// 对 950 条评测集 hit@1 是 853→848（负收益）。原因是 unicode61 本来就把 `_ - . /` 当分隔符，
// FTS5 的引号短语在索引/查询两侧做同样的切分，所以"写法不同但词相同"的情况本来就命中，
// 额外分支只是引入噪声。不要再加。
func wordQueryJoin(norm string, or bool) string {
	fields := strings.Fields(norm)
	if len(fields) == 0 {
		return ""
	}
	for i, f := range fields {
		fields[i] = `"` + strings.ReplaceAll(f, `"`, `""`) + `"`
	}
	join := " "
	if or {
		join = " OR "
	}
	return strings.Join(fields, join)
}

// cjkTermsQuery 按词分别做 bigram 短语，词间 AND/OR。
// 关键：整串 bigram 短语会把词边界切成假 token（"中文两字词" 之后紧跟 "0" 会产生 "词0"），
// 实测多词中文查询用整串短语必然 0 命中，必须逐词成短语。
func cjkTermsQuery(norm string, or bool) string {
	var parts []string
	for _, t := range strings.Fields(norm) {
		if b := store.Bigrams(t); b != "" {
			parts = append(parts, phraseQuery(b))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	join := " "
	if or {
		join = " OR "
	}
	return strings.Join(parts, join)
}

// trigramTokens 一个词的全部 3 字窗口（按 rune 切；FTS5 的 trigram 分词器也是按字符）。
//
// 少于 3 个字符返回 nil：trigram 索引里没有它的 token，查了也白查。
func trigramTokens(s string) []string {
	r := []rune(s)
	if len(r) < 3 {
		return nil
	}
	out := make([]string, 0, len(r)-2)
	for i := 0; i+3 <= len(r); i++ {
		out = append(out, string(r[i:i+3]))
	}
	return out
}

// trigramAndMax 一条查询做 MATCH 时最多用几个三元组（按词均分，每词下限 3）。
//
// 为什么不是"全用"：detail=column 没有位置列表，N 个三元组要交集 N 条 posting list ——
// 长标识符（13 个三元组）实测比原来的短语查询还慢（needles p50 22→26）。
// 而"选中的这些三元组都出现"本身就是**真正的超集**（任何子串都含自己的全部三元组），
// 精确性交给 `instr()`，所以抽几个就够：抽得越少越快、候选越多、instr 的代价越大。
//
// 实测（needles-950，同一份库同一份代码，p50/p95 ms）：
//
//	全用（13 个）     26 / 70
//	每词 6 个         22 / 71
//	每词上限 4 个     21 / 67
//	**按查询均分 6**   18~19 / 60~63   ← 现值
//	（原形态 detail=full + 短语查询  22 / 61，同一份数据）
const trigramAndMax = 6

// trigramAndOfBudget 同上，但按给定预算抽三元组（首尾必取）。预算越小越快、候选越多，
// 精确性由 instr 兜底。
func trigramAndOfBudget(s string, max int) string {
	toks := trigramTokens(s)
	if len(toks) == 0 {
		return ""
	}
	if max < 3 {
		max = 3
	}
	picked := toks
	if len(toks) > max {
		picked = make([]string, 0, max)
		step := float64(len(toks)-1) / float64(max-1)
		for i := 0; i < max; i++ {
			idx := int(float64(i) * step)
			if idx >= len(toks) {
				idx = len(toks) - 1
			}
			picked = append(picked, toks[idx])
		}
	}
	parts := make([]string, 0, len(picked))
	for _, t := range picked {
		parts = append(parts, phraseQuery(t))
	}
	return strings.Join(parts, " ")
}

// trgmAndQuery 子串路的查询（与 trgmCandidateSQL 配套）。
//
//   - match：每个词一个"三元组 AND"，词间 AND（or=false，精确优先）或 OR（or=true，兜底轮）；
//   - exact：这些词的原文，供 `instr()` 逐字校验（三元组 AND 只保证"都出现过"）。
//
// 为什么不用短语查询：索引是 detail=column（省 96 MB 位置列表），而 FTS5 在 detail!=full 时
// 直接报 "phrase queries are not supported" —— 所以短语语义由 instr 在 SQL 里补回来。
//
// 预算分摊：三元组总预算 trigramAndMax 按词数均分（每词下限 3）。多词查询如果每词都给 6 个，
// 交集数量会翻几倍而候选并没有少很多 —— 实测 p50 22 → 18 ms。
func trgmAndQuery(norm string, or bool) (match string, exact []string) {
	var usable []string
	for _, t := range strings.Fields(norm) {
		if len(trigramTokens(t)) > 0 {
			usable = append(usable, t)
		}
	}
	if len(usable) == 0 {
		return "", nil
	}
	per := trigramAndMax / len(usable)
	if per < 3 {
		per = 3
	}
	parts := make([]string, 0, len(usable))
	for _, t := range usable {
		parts = append(parts, trigramAndOfBudget(t, per))
		exact = append(exact, t)
	}
	join := " "
	if or {
		join = " OR "
	}
	return strings.Join(parts, join), exact
}

// phraseQuery 短语查询（bigram 序列与 trigram 子串都用它）。
func phraseQuery(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// laneArgs 一条 lane 的绑定参数。
//
// 普通 lane 是 `?1` MATCH / `?2` 条数 /（可选）`?3` 时间过滤；子串路额外绑定"必须逐字出现"
// 的短语（`?4` 起），顺序与 trgmCandidateSQL/trgmCountSQL 里的 instr 子句一一对应。
func laneArgs(ln lane, limit int, excludeSince int64) []any {
	if ln.args != nil {
		return ln.args(ln.arg, limit, excludeSince)
	}
	if excludeSince > 0 {
		return []any{ln.arg, limit, excludeSince}
	}
	return []any{ln.arg, limit}
}

// rerankByTitleLane 名前 K 名按 RRF(主名次, 标题通道名次) 重排，其余顺序不动。
//
// 两个理由：① 只动头部，尾部（h8 之后的噪声）不受影响，精确集结构上不会被搅；
// ② 标题通道里没有的会话保持原名次分（等价于"这条通道对它没话可说"）——
//
//	不能因为"没被标题命中"就扣分，否则等于把精确集整批降级。
func rerankByTitleLane(sids []string, lane map[string]int, topK int, alpha float64) []string {
	if topK <= 0 || topK > len(sids) {
		topK = len(sids)
	}
	k := rrfK
	type row struct {
		idx   int
		sid   string
		score float64
	}
	// 只重排**真会话**：note:/page:/doc: 这些伪 id 是另一套证据体系（结论/聚合/文档），
	// 把它们卷进会话的名次重排会让笔记掉位（实测 notes-20 10→8 @1）。
	var slots []int
	var head []row
	for i := 0; i < topK; i++ {
		if isPseudoID(sids[i]) {
			continue
		}
		sc := 1.0 / (k + float64(i+1))
		if rank, ok := lane[sids[i]]; ok && alpha > 0 {
			// 标题通道按名次折算成分数（与主名次等权：实测等权时复述 h1 +11 且 h3/h8 一条不掉；
			// 0.6 再多 +1 @1 但 h3 −1，不值）。
			sc += alpha / (k + float64(rank))
		}
		slots = append(slots, i)
		head = append(head, row{i, sids[i], sc})
	}
	if len(head) < 2 {
		return sids
	}
	sort.SliceStable(head, func(a, b int) bool {
		if head[a].score != head[b].score {
			return head[a].score > head[b].score
		}
		return head[a].sid < head[b].sid
	})
	out := append([]string(nil), sids...)
	for j, slot := range slots { // 写回原来的会话槽位，伪 id 的位置一个不动
		out[slot] = head[j].sid
	}
	return out
}

// isPseudoID 召回结果里的非会话 id（笔记/页/文档）。
func isPseudoID(sid string) bool {
	return strings.HasPrefix(sid, "note:") || strings.HasPrefix(sid, "page:") || strings.HasPrefix(sid, "doc:")
}

// partialTermSubsets "缺一个词"的子集（部分证据准入用）。
//
// 只对 3~4 个词的查询生成（2 词时"缺一个"= 单词查询，噪声太大；5 词以上子集太多、延迟翻倍）。
// 带路径/标识符形状字符的查询直接跳过：那类查询要的是**逐字命中**，放宽项只会灌噪声（§82 的老结论）。
func partialTermSubsets(norm string) []string {
	if strings.ContainsAny(norm, "/\\_=()$[]{}<>|;") {
		return nil
	}
	words := strings.Fields(norm)
	if len(words) < 3 || len(words) > 4 {
		return nil
	}
	out := make([]string, 0, len(words))
	for i := range words {
		sub := make([]string, 0, len(words)-1)
		for j, w := range words {
			if j != i {
				sub = append(sub, w)
			}
		}
		out = append(out, strings.Join(sub, " "))
	}
	return out
}
