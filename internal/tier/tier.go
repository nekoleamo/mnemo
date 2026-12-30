// Package tier 定义 mnemo 的**档位边界**：哪些能力属于 base（零模型），哪些属于 pro（要用模型）。
//
// 为什么要有这个包，而不是继续在代码里散落 `if tier != "pro"`：
//
//	这个项目的核心承诺是"base 档召回全程零模型调用，线上和本地都不行"。
//	承诺要守得住，就必须有一条**可枚举、可测试**的边界 —— 加一个新通道时，
//	人必须在这个表里登记"要不要模型"，否则测试会红（见 tier_test.go 与
//	retrieve 的 TestVectorLaneGates）。散落的条件判断守不住这条线：
//	2026-11-24 之前就出现过"文档说 pro 只影响 fix/orient、实际主链路也在调模型"的错误，
//	根因正是边界只写在文档里。
//
// 分工：
//   - base = 全部零模型能力（FTS/trigram/合成问/模板问/笔记/LSA/页/聚类/抽取式写页…）
//   - pro  = base 的全部 + 需要模型的能力（embedding 召回、离线生成、模型写页…）
//
// 铁律：**pro 是 base 的超集**。pro 档不允许缺少任何零模型能力，base 档不允许调用任何模型。
package tier

import (
	"fmt"
	"os"
	"strings"
)

// Tier 档位。
type Tier string

const (
	Base Tier = "base" // 零模型：召回全程不调模型（线上/本地都不调）
	Pro  Tier = "pro"  // 允许模型：embedding 召回、离线生成、模型写页
)

// Parse 解析档位字符串（空串 = base）。
func Parse(s string) (Tier, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "base":
		return Base, nil
	case "pro":
		return Pro, nil
	}
	return "", fmt.Errorf("档位只能是 base 或 pro（拿到 %q）", s)
}

// Resolve 决定"这次运行用哪个档位"：环境变量 MNEMO_TIER 优先于库里的 meta.tier。
//
// 为什么允许覆盖：pro 档的派生数据（向量）建好之后，同一个人可能想临时跑一次
// base 行为做对照（`MNEMO_TIER=base`），或者反之临时试一次模型能力。
// 但**库里的档位是默认值**，临时覆盖不改库 —— 免得一次试跑把"零模型"的承诺改掉。
func Resolve(dbTier string) Tier {
	if v := strings.TrimSpace(os.Getenv("MNEMO_TIER")); v != "" {
		if t, err := Parse(v); err == nil {
			return t
		}
	}
	if t, err := Parse(dbTier); err == nil {
		return t
	}
	return Base
}

// Valid 是否合法档位。
func Valid(t Tier) bool { return t == Base || t == Pro }

// Kind 能力的实现方式。
type Kind string

const (
	// Lexical 纯词法/统计：SQL、FTS、bigram、模板。永远零模型。
	Lexical Kind = "lexical"
	// Derived 派生数据：离线算好存进库，运行时只读（LSA 低秩分解、提纲、聚类、路径计数）。
	Derived Kind = "derived"
	// Imported 离线由外部工具/人产出，导入即用（doc2query 合成问、笔记）。
	Imported Kind = "imported"
	// Model 运行时就要调模型（本地或线上）：embedding 召回。
	Model Kind = "model"
	// ModelOffline 离线才调模型、运行时只读派生结果：模型写页、模型生成摘要。
	ModelOffline Kind = "model-offline"
)

// NeedsModel 这种实现方式是否需要模型。
func (k Kind) NeedsModel() bool { return k == Model || k == ModelOffline }

// Gate 档位闸门：这条能力是不是"只在 pro 档存在"。
//
// 为什么与 Kind 正交：Kind 答"要不要模型"，Gate 答"要不要 pro"。绝大多数时候两者同向，
// 但有一个例外 —— `mcp-remember`（agent 把结论写回库）**一次模型都不调**，却只该在 pro 档出现
// （base 档承诺纯读取）。2026-12-04 之前它靠 `Kind: ModelOffline` 冒充"要模型"来借闸门，
// 代价是 `model on/off` 对它没意义、`mnemo model ls` 得靠探活方式特判、GUI 里
// `needs_model` 是假话 —— 一份自认撒谎的表，比没有表更难守。
type Gate string

const (
	GateNone Gate = ""    // 不额外限制：零模型能力对 base 可见
	GatePro  Gate = "pro" // 只在 pro 档：即使不调模型
)

// NeedsPro 这项能力是否需要 pro 档（要模型的能力天然需要）。
func (c Capability) NeedsPro() bool { return c.Kind.NeedsModel() || c.Gate == GatePro }

// Capability 一项能力。
type Capability struct {
	Key      string // 稳定的键（env 开关、文档、status 输出都用它）
	Name     string // 人看的名字
	Kind     Kind
	Gate     Gate   // 额外的档位闸门（只有"零模型但只属于 pro"的能力才写）
	Default  bool   // 默认是否启用
	Note     string // 一句话结论（"值不值得开"），数字放 Evidence
	Evidence Evidence
	Env      []string // 这条能力拥有的旋钮（`MNEMO_CAP_<KEY>=0` 会把它们置 0；只对零模型能力生效）
}

// Evidence 一条能力的实测依据：哪套集、什么口径、两档各多少。
//
// 为什么单独成字段：数字混在 Note 里就没人知道它是哪次实验、分母多少。
// 2026-12-04 对账时同一句"复述 60"在两个文件里是 5/13/18 → 10/21/27（n=28）
// 与 12/21/34 → 17/42/51（n=60）—— 两套都对，但读者无法判断该按哪个决策。
//
// 纪律：
//   - 这里是"当时那次决定性实验"，**当前基线只在 docs/实测与基线.md**，不要两边都写；
//   - 有三元组数字就必须有 Set（`TestNotesCarryProvenance` 会拦）；
//   - Date 按实测那天写，找不到就别编（留空比编一个更诚实）。
type Evidence struct {
	Set  string // 评测集 basename，如 "paraphrase-60"
	Date string // 口径日期 YYYY-MM-DD
	N    int    // 分母（0 = 不写）
	Base string // base 档当时的值，如 "5/13/18" 或 "895@8"
	Pro  string // pro 档当时的值（空 = 那套集只跑了一档）
}

// All 能力总表 —— **加新通道必须在这里登记**。
//
// 排序：先按档位（base 全部在前），再按重要性。
//
// 它是私有的：能力表是"唯一事实源"，允许任何包 append/replace 就等于允许别人改真相
// （测试里最容易发生：一次 append 让后面的用例看到多出来的能力）。要读就用 All()。
// defaultOnModelCaps 允许"默认开着"的模型能力，以及**为什么允许**。
//
// 铁律是"需要模型的能力一律 opt-in"（装了没用不该悄悄产生费用）。例外必须在这里登记理由，
// 否则 `TestModelCapsAreOptIn` 会拦住 —— 例外没有登记就等于偷偷花钱。
var defaultOnModelCaps = map[string]string{
	"doc-vector": "默认通道是本机 embedding（0 元），而且这条历史上一直在 pro 档自动跑：" +
		"开关 2026-12-05 才接上，把默认改成关等于静默掉分（doc-30 9/15/18 → 11/20/26）。" +
		"换远端 embedding 想省额度就 `mnemo model off doc-vector`（现在真关得掉）",
}

var all = []Capability{
	// ---- base：零模型 ----
	{Key: "fts", Name: "词法召回（FTS + bigram + trigram）", Kind: Lexical, Default: true,
		Note: "主链路；950 精确集 hit@8 895"},
	{Key: "synth-template", Name: "模板问（会话画像 → 模板句）", Kind: Lexical, Default: true,
		Env:  []string{"MNEMO_PRIOR_TEMPLATE"},
		Note: "零模型，455/480 会话覆盖"},
	{Key: "synth-doc2query", Name: "合成问（doc2query，离线生成后导入）", Kind: Imported, Default: true,
		Env:  []string{"MNEMO_PRIOR_SYNTH", "MNEMO_PRIOR_SYNTH_EN"},
		Note: "生成用过模型，但**运行时零调用**；377/480 覆盖，复述集主力"},
	{Key: "notes", Name: "笔记层（结论召回）", Kind: Imported, Default: true,
		Env: []string{"MNEMO_PRIOR_NOTE", "MNEMO_NOTE_IDENT", "MNEMO_NOTE_PROJ_BONUS", "MNEMO_NOTE_OFFPROJECT", "MNEMO_NOTE_MIN", "MNEMO_NOTE_GATE", "MNEMO_NOTE_GATE_MIXED", "MNEMO_PRIOR_IMPORTANCE", "MNEMO_NOTE_ORPHAN_W", "MNEMO_NOTE_AGE_W", "MNEMO_NOTE_AGE_HALF", "MNEMO_DECAY_ANCHOR",
			"MNEMO_CONF_MIN", "MNEMO_COV_RERANK", "MNEMO_COV_RERANK_W", "MNEMO_COV_RERANK_TOP", "MNEMO_COV_RERANK_QONLY",
			"MNEMO_COV_RERANK_WEAK_ONLY", "MNEMO_COV_RERANK_MIN_WORDS", "MNEMO_COV_RERANK_TOP1_MAX_COV",
			"MNEMO_COV_RERANK_MIN_GAIN", "MNEMO_COV_RERANK_MIN_COV", "MNEMO_COV_RERANK_GATE", "MNEMO_COV_RERANK_IDF",
			"MNEMO_COV_RERANK_EVENT", "MNEMO_COV_SCORE_W", "MNEMO_COV_SCORE_TOP", "MNEMO_COV_SCORE_MAX_TERMS",
			"MNEMO_COV_LANE_W", "MNEMO_COV_LANE_MAX", "MNEMO_COV_LANE_MIN",
			"MNEMO_MULTIHOP_TERM_MIN_DF", "MNEMO_MULTIHOP_TERM_W", "MNEMO_TEMPORAL_RERANK"},
		Note:     "w=0.4 + 标识符降权；笔记层的问题只有它答得出来（hit@k 持平就算赢）",
		Evidence: Evidence{Set: "notes-20", N: 20, Base: "10/10/10"}},
	{Key: "fact-verify", Name: "事实级核验与注入块自检（零模型，P0）", Kind: Lexical, Default: false,
		Env: []string{"MNEMO_FACT_VERIFY_MODE", "MNEMO_ANSWER_GATE", "MNEMO_ANSWER_GATE_CONF"},
		Note: "默认全关（off/0）：只打标 Hit.HasActiveFact 与 inject --json 自检，不改命中与注入文本；" +
			"回滚 = 环境变量设回 off/0（MNEMO_CAP_FACT_VERIFY=0 置 0 后同样退回 off）"},
	{Key: "page", Name: "页层（人工/抽取式页，成员是会话）", Kind: Derived, Default: true,
		Env:  []string{"MNEMO_PRIOR_PAGE", "MNEMO_PAGE_IDENT", "MNEMO_PAGE_MEMBER", "MNEMO_PAGE_OFFPROJECT", "MNEMO_PAGE_MIN", "MNEMO_PAGE_GATE", "MNEMO_PAGE_EXPAND", "MNEMO_PAGE_EXPAND_KEEP", "MNEMO_PAGE_EXPAND_MARGIN", "MNEMO_PAGE_EXPAND_MIN_TERMS"},
		Note: "手写页 w=0.25；hit@k 中性，价值在'点进去能看懂'"},
	{Key: "page-extractive", Name: "抽取式写页（零模型）", Kind: Derived, Default: true,
		Note: "质量 1.80 > 模型写 1.60，0 token / 1.5 s（20 簇）"},
	{Key: "cluster", Name: "会话聚类底座（LSA 坐标，供 page build 用）", Kind: Derived, Default: true,
		Note: "离线 SVD，零模型；**不再作为召回通道**（做过，零收益 §18），只给页提供簇"},
	{Key: "doc", Name: "外部文档层（索引目录文本；命中挂尾，不占排名）", Kind: Derived, Default: true,
		Env: []string{"MNEMO_PRIOR_DOC", "MNEMO_DOC_MODE", "MNEMO_DOC_TAIL", "MNEMO_DOC_TAIL_N", "MNEMO_DOC_IDENT", "MNEMO_DOC_PATH", "MNEMO_DOC_MIN", "MNEMO_DOC_GATE", "MNEMO_DOC_IDENT_GATE"},
		Note: "索引后默认可用：命中挂在真实结果之后（Tail=true），" +
			"全量评测集指标一字不差、延迟 +0~1 ms；提问式查询才挂、inject 永不读（MNEMO_DOC_TAIL=0 可关）。" +
			"独立入口 doc find 命中 8/10；混排（MNEMO_DOC_MODE=mix）会拖累精确集 856→823，别开"},
	{Key: "reflect", Name: "reflect：摆出「当初为什么这么定」的证据（零模型，不生成）", Kind: Derived, Default: true,
		Note: "沿引用链（笔记来源会话 / 页成员会话）取证据；不调模型，每条带引用可核对"},
	{Key: "sync", Name: "跨机器同步（笔记/页/合成问）", Kind: Imported, Default: true,
		Note: "只搬结论层，不搬原始 transcript；5k 条 1.6 MB，重复导入零变化"},

	// ---- pro：需要模型 ----
	{Key: "vector-embed", Name: "embedding 向量召回（本机 0.6B 为现役）", Kind: Model, Default: false,
		Env: []string{"MNEMO_VECTOR", "MNEMO_VECTOR_MAIN", "MNEMO_PRIOR_VECTOR", "MNEMO_VECTOR_MIN", "MNEMO_VECTOR_TOP",
			"MNEMO_VECTOR_SIM", "MNEMO_VECTOR_WEAK", "MNEMO_VECTOR_GATE", "MNEMO_VECTOR_GATE_EN", "MNEMO_VECTOR_GATE_EN_WORDS",
			"MNEMO_VECTOR_GATE_EN_STOP", "MNEMO_VECTOR_GATE_EN_W", "MNEMO_VECTOR_EN_BOOST", "MNEMO_VECTOR_FALLBACK",
			"MNEMO_VECTOR_ON_WEAK", "MNEMO_VECTOR_TIMEOUT_MS", "MNEMO_VECTOR_LEN_DAMP", "MNEMO_VECTOR_RERANK", "MNEMO_VECTOR_NOTE_DAMP"},
		Note: "pro 档默认开；这是它值不值得开的决定性实验，**当前基线看 [实测与基线.md](实测与基线.md)**。" +
			"主链路 p50 14→40 ms。本机只常驻 0.6B（200 MB / 25 ms）；4B 与线上是升级项，见 docs/embedding-选型.md",
		Evidence: Evidence{Set: "paraphrase-60", Date: "2026-11-29", N: 60, Base: "12/21/34", Pro: "17/42/51"}},
	{Key: "vector-build", Name: "构建会话向量（调 embedding 服务）", Kind: Model, Default: false,
		Note: "离线一次，480 会话约 3.5 分钟"},
	{Key: "rerank-local", Name: "本地 cross-encoder 重排（llama.cpp --rerank，只动头部名次）", Kind: Model, Default: false,
		// MNEMO_RERANK_URL 也登记进来（它是开关本身）—— 但不会被置 0：ApplyKillSwitches
		// 只动零模型能力，pro 能力的关闭走 Allows/MNEMO_CAP_，否则置 "0" 会被当成一个地址。
		Env: []string{"MNEMO_RERANK_URL", "MNEMO_RERANK_TOPN", "MNEMO_RERANK_INJECT_TOPN", "MNEMO_RERANK_TIMEOUT_MS",
			"MNEMO_RERANK_DOC_BYTES", "MNEMO_RERANK_TEXT", "MNEMO_RERANK_GATE", "MNEMO_RERANK_LANG"},
		Note: "默认关（MNEMO_RERANK_URL 留空即完全回滚）；开时头部 20 候选重排，" +
			"20 段 p50 215 ms / p95 290 ms（M3，-ngl 99 -t 8），服务挂了/超时一律放行原顺序。" +
			"paraphrase-60 hit@1 实测见 docs/embedding-选型.md §6.6。" +
			"**外发边界**：地址指向非本机时只有 MNEMO_RERANK_REMOTE=1 才发（否则代码里拦死、一个包都不发），" +
			"发的是查询原句 + ≤20 段 × 240 B 标题/片段（docs/环境变量.md §八·补3）"},
	{Key: "doc-vector", Name: "文档段向量（doc find 内部两路 RRF）", Kind: Model, Default: true,
		Note: "**默认开**（2026-12-05 从 false 改 true，理由见 defaultOnModelCaps）：这条路历史上就一直随 pro 档跑，" +
			"开关是 2026-12-05 才真正接上的（那之前 `model off` 对它无效）。嫌 +75 ms 现在真能关掉。" +
			"离线建一次 `vector build --kind doc`（5810 段 / 1.5~3 分钟，int8 5.9 MB）；" +
			"超时/服务不在线静默退回纯 FTS；**不进会话召回、不进注入尾部**（主链路预算不动）",
		Evidence: Evidence{Set: "doc-30", Date: "2026-12-05", N: 30, Base: "9/15/18", Pro: "11/20/26"}},
	{Key: "synth-generate", Name: "离线生成合成问（走模型）", Kind: ModelOffline, Default: false,
		Note: "mnemo 本身不调模型：export → 外部批处理 → import，所以这条是 pro 的'流程'而不是运行时"},
	{Key: "note-refine", Name: "笔记改写（零模型找候选 + LLM 补全自包含）", Kind: ModelOffline, Default: false,
		Note: "offline 两段式，mnemo 自己不发请求。实测：零模型直抽 0.08 / 纯 LLM 0.83 / **候选+改写 1.17**"},
	{Key: "deep-rerank", Name: "深挖重排（listwise：把候选会话交给模型排序）", Kind: ModelOffline, Default: false,
		Note: "显式 `--deep` 才跑，16 s/查询；实测 paraphrase-60 hit@1 18→45（title-only 最好）。" +
			"走 llm_cmd 外部批处理，mnemo 自己不发请求；inject/mcp 永不触发"},
	{Key: "page-llm", Name: "模型写页（读会话片段写'为什么'）", Kind: ModelOffline, Default: false,
		Note: "实测 20 簇 0.0939 元 / 193 s，质量 1.60 不如抽取式 1.80；默认关"},
	{Key: "fact-extract", Name: "事实层抽取（会话 → subject/claim/出处）", Kind: ModelOffline, Default: false,
		Env: []string{"MNEMO_PRIOR_FACT", "MNEMO_FACT_DEBUG", "MNEMO_FACT_MIN", "MNEMO_FACT_TOP"},
		Note: "只进 reflect 当证据，**不参与召回排名**（所以换模型/重跑都不改变 hit@k）；" +
			"同 (project, subject) 的新事实取代旧事实"},
	{Key: "mcp-remember", Name: "MCP 记忆块写入（agent 把结论写回库，落 pending 笔记）", Kind: Imported, Gate: GatePro, Default: false,
		Note: "**只在 pro 档**：base 档承诺纯读取。写入必须带来源会话，且是 pending（人确认后才进召回）——" +
			"否则 agent 会把自己的误判当历史证据再读回来。它一次模型都不调：限制它的是 Gate=pro，不是 Kind"},
	{Key: "digest", Name: "周报归纳（把这周的笔记/事实/页编成带引用的一条条要点）", Kind: ModelOffline, Default: false,
		Note: "两段式：喂已落库的**结论**而不是原始 transcript；每条必须带 note:/fact:/page: 引用，落库为 pending 笔记"},
	{Key: "rel-extract", Name: "关系层（两段式：实体之间 4 类闭集关系 + 必带证据）", Kind: ModelOffline, Default: false,
		Note: "**已判否（四轮实验，口径见 Evidence）：密度逐轮下降、精度 71%→38%**，" +
			"瓶颈在素材（卡片是摘要不是断言集）。能力保留作底座，默认关不变；" +
			"关系现在走写时声明（`note rel`，declared 边），不再从摘要里批量抽；" +
			"只在 `ent find --rel` / `ent graph` 出现，不进召回排名",
		Evidence: Evidence{Set: "rel-set", Date: "2026-11-29"}},
	{Key: "note-contradict", Name: "笔记边判「结论相反」（结论的演化关系）", Kind: ModelOffline, Default: false,
		Note: "两段式：只在已有 related 边里挑近邻对判矛盾，判过的写 contradicts / compatible 不再重问。" +
			"不参与召回排序（边先存在，要不要进排名得先量）"},
	{Key: "card-refine", Name: "卡片首屏改写（把流水账改成一句结论）", Kind: ModelOffline, Default: false,
		Note: "**实测负结果**：只写 cards.lead，事实命中 en-facts 11→2/59、en-holdout 31→9/59" +
			"（§88：120 字符一句话必然丢错点；lead 留空 = 用 digest 最好）。能力与两段式管线保留作底座"},
}

// All 能力总表的一份副本（调用方随便改，改不到真相）。
func All() []Capability {
	out := make([]Capability, len(all))
	copy(out, all)
	return out
}

// For 返回该档位下可用的能力（pro = base 超集）。
func For(t Tier) []Capability {
	if t == Pro {
		return All()
	}
	var out []Capability
	for _, c := range all {
		if !c.NeedsPro() {
			out = append(out, c)
		}
	}
	return out
}

// Source 当前档位的来源。*store.DB 天然满足（它已经有 `Tier() string`），
// 这里只声明接口，省得 tier 反向依赖 store。
//
// 有了它，档位判断就只剩两种写法：`Usable(src, "能力key")` 与 `IsPro(t)` ——
// 任何地方都不用再写 `tier.Resolve(x.Tier()) == tier.Pro` 这种比较。
// 区别在改表那天才看得见：比较不会跟着能力变（Kind 改了、能力挪出 pro 了，比较照旧），
// 而 key 会 —— 能力表是唯一事实源，判断就该按表来。
//
// 这条不只是风格：2026-11-24 的边界失守就发生在"比较散落在四处"的代码里。
// 现在 `TestNoRawTierCompare` 会挡住包外的裸比较。
type Source interface{ Tier() string }

// Usable 这项能力在**当前档位**下是否可用（env 覆盖也算在内）。
//
// 例：`tier.Usable(db, "rerank-local")`，而不是 `tier.Resolve(db.Tier()) == tier.Pro`。
func Usable(src Source, key string) bool { return Allows(Resolve(src.Tier()), key) }

// UsableIn 同上，但档位来自一个已知的字符串（召回层缓存了 `r.tier()`，不必每轮再取一次库）。
func UsableIn(dbTier, key string) bool { return Allows(Resolve(dbTier), key) }

// IsPro 当前档位是否带模型能力。
//
// 只给"问的是档位本身"的地方用（例如界面上那句「想同时看 pro 就另起一个 --tier pro」）。
// 问"这条能力能不能用"要写 Usable —— 它会随能力表变化，IsPro 不会。
func IsPro(t Tier) bool { return t == Pro }

// unownedPrefixes 不挂在任何能力上的旋钮，以及"为什么它没有 kill switch"。
//
// 与 Capability.Env 一起被 `TestCapabilityEnvCoversRegistry` 检查（在 internal/retrieve 里，
// 因为注册表在那边）：registry 里每个旋钮**要么**被某条能力拥有，**要么**在这里有一条理由。
// 为什么要有这一半：能力表说"`MNEMO_CAP_NOTES=0` 会关掉笔记"，就得保证笔记的旋钮一个不漏；
// 而"关掉一个融合权重"根本不是关能力（`MNEMO_RRF_K=0` 会把名次分算成 0），列出来反而危险。
var unownedPrefixes = []struct{ Prefix, Why string }{
	{"MNEMO_RRF", "融合常数（名次分公式），改它等于改所有通道的相对权重，没有\"关掉\"语义"},
	{"MNEMO_LANE_", "候选生成（lane）：置 0 会缺候选而不是关一条能力"},
	{"MNEMO_PER_SESSION_TOP", "截断规则：每条会话最多进几个候选"},
	{"MNEMO_TIE_RECENCY", "并列时的取舍规则"},
	{"MNEMO_PARTIAL_", "部分词兜底路（主链路补召回）"},
	{"MNEMO_OR_", "OR 兜底路（主链路补召回）"},
	{"MNEMO_COV_", "覆盖度旁路（只在候选不足时启用）"},
	{"MNEMO_WEAK_INJECT", "弱命中注入阈值（注入条数的闸，不是一条能力）"},
	{"MNEMO_PRIOR_TITLE", "标题先验：作用于**全部**查询的排序，关掉不是\"关一条能力\"而是整体降级"},
	{"MNEMO_PRIOR_PATH", "路径先验：同上（全局排序项）"},
	{"MNEMO_PRIOR_TURN", "轮次先验：同上"},
	{"MNEMO_PRIOR_TOOLCALL", "工具调用先验：同上"},
	{"MNEMO_PRIOR_MATCHES", "命中数权重：同上"},
	{"MNEMO_PRIOR_RECENCY", "时间衰减：同上"},
	{"MNEMO_TITLE_", "标题通道（会话不在会话表里的兜底路，没有独立能力 key）"},
	{"MNEMO_NOTE_REL_", "笔记边的调参：边由 note links 建，没有独立能力 key"},
	{"MNEMO_NOTE_CONFLICT", "笔记矛盾标记（写法与 above 不同：0 = 不过滤）"},

	{"MNEMO_CARD_", "会话卡通道：卡片由 card build 产出，没有独立能力 key（默认关）"},
	{"MNEMO_FAMILY_", "家族通道（父子边补头部，**默认开**）：`MNEMO_FAMILY_EXPAND=0` 就是关，但它不是一条 tier 能力 —— 零模型、不花模型配额，与 `MNEMO_CARD_` 同类；前缀下其余的是它的阈值与来源白名单（_SEEDS/_MAX/_KEEP/_MIN_IN/_SKIP_SOURCES），置 0 的语义是“这条通道一条也不补”而不是“关掉某条能力”"},
	{"MNEMO_PRIOR_CARD", "会话卡的召回权重（同上：没有独立能力 key，默认 0）"},
	{"MNEMO_NOTE_STATE_TAG", "渲染层开关：给 provisional 笔记加 `(待核)` 前缀。它不改排序/命中，只改「模型看到什么」——置 0 不是关一条能力，是「不加这个提示」"},
	{"MNEMO_EMBED_", "embedding 目标（地址/模型/key）：这是配置项，开关是 MNEMO_VECTOR / MNEMO_DOC_VECTOR"},
	{"MNEMO_SNIPPET_", "渲染层旋钮（MCP 响应里给几条正文、每条多少字节）：它只改「人/模型看到什么」，不改召回与排序 —— 默认 2（置 0 的语义是「回到只给命中事件的旧形状」），不是关一条能力"},
	{"MNEMO_RERANK_REMOTE", "外发闸（不是 kill switch）：置 0 不关重排 —— 本机地址照常重排，它只决定\"请求能不能出机器\"。真正的开关是 MNEMO_RERANK_URL（留空即关）"},
}

// UnownedReason 这个旋钮为什么没有能力归属（空串 = 它必须被某条能力拥有）。
func UnownedReason(knob string) string {
	for _, u := range unownedPrefixes {
		if strings.HasPrefix(knob, u.Prefix) {
			return u.Why
		}
	}
	return ""
}

// KillSwitchEnv 能力的总开关环境变量名：`mnemo_cap_notes=0` 那种写法统一到 `MNEMO_CAP_<KEY>`。
func KillSwitchEnv(key string) string {
	return "MNEMO_CAP_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
}

// KillReason 能力被总开关关掉时的统一说法；没被关掉返回空串。
//
// 为什么要单独判：`Usable` 为假不只因为 base 档 —— 也可能是 `MNEMO_CAP_<KEY>=0`
// 显式关掉。那种情况切 pro 也不生效，把原因一律写成"base 档"会让用户照做一场空
// （2026-12-30 审查）。所有包共用这一句，别再各自拼一份。
func KillReason(key string) string {
	if !Killed(key) {
		return ""
	}
	return fmt.Sprintf("%s 被 %s 关闭：切到 pro 档也不会生效（要启用先去掉这个环境变量）",
		key, KillSwitchEnv(key))
}

// Killed 这条能力是否被 `MNEMO_CAP_<KEY>=0` 关掉。
//
// 为什么需要它：118 个旋钮各自能调参数，却没有一个"关掉这条能力"的统一入口 ——
// 做消融时只能去读代码拼环境变量（README 里那些消融表就是这么来的，读者无法复现）。
// 现在一条能力一个总开关，命名与服务端的 `MNEMO_VECTOR` / `MNEMO_DOC_VECTOR` 同一个形状。
//
// 约定：只有 `0`/`off`/`false` 表示"关"，其它值（含 `1`）**不强制开** ——
// 默认关的纪律（需要模型的能力一律 opt-in）不能被一个环境变量绕过。
func Killed(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(KillSwitchEnv(key)))) {
	case "0", "off", "false":
		return true
	}
	return false
}

// LookupEnv 这条能力声明的旋钮（没登记 = nil）。
func LookupEnv(key string) []string {
	if c, ok := Lookup(key); ok {
		return c.Env
	}
	return nil
}

// KillApplied 关掉一条能力时实际置 0 了哪些旋钮（给启动时的那行提示用）。
type KillApplied struct {
	Key  string
	Name string
	Env  []string
}

// ApplyKillSwitches 把 `MNEMO_CAP_<KEY>=0` 落到实处：零模型能力的召回**不查 tier**，
// 光让 Allows 返回 false 拦不住它们，所以只能把它们的旋钮置 0（`envFloat` 见到 0 就是"这条通道关"）。
//
// 只处理零模型能力：pro 能力的闸门本来就走 `Allows`（那里已经能看见 Killed），
// 而把它们旋钮置 0 有反噬 —— `MNEMO_RERANK_URL=0` 会被当成一个地址。
//
// 副作用要说清：这里是 `os.Setenv`，**子进程继承**（`mnemo` 自 spawn 的后台维护也会带着 0 跑）——
// 语义一致（能力确实关了），但排查环境时要知道它是被启动时改过的。
func ApplyKillSwitches(setenv func(k, v string) error) []KillApplied {
	var out []KillApplied
	for _, c := range all {
		if c.NeedsPro() || !Killed(c.Key) || len(c.Env) == 0 {
			continue
		}
		for _, e := range c.Env {
			_ = setenv(e, "0")
		}
		out = append(out, KillApplied{Key: c.Key, Name: c.Name, Env: c.Env})
	}
	return out
}

// Allows 该档位能不能用这项能力。
//
// 总开关（`MNEMO_CAP_<KEY>=0`）在这里生效：它压过档位与能力专属开关 —— "我要它闭嘴"优先于
// "这一档准不准"，否则关掉一条能力还得先想它在哪一档。
func Allows(t Tier, key string) bool {
	c, ok := Lookup(key)
	if !ok {
		return false // 没登记 = 不许用（宁可少做，不可悄悄加一条模型路径）
	}
	if Killed(key) {
		return false
	}
	if c.NeedsPro() {
		return t == Pro
	}
	return true
}

// Lookup 按 key 查能力。
func Lookup(key string) (Capability, bool) {
	for _, c := range all {
		if c.Key == key {
			return c, true
		}
	}
	return Capability{}, false
}

// ProCaps 只属于 pro 的能力 = 要模型的 + 显式 Gate=pro 的（如 mcp-remember）。
//
// 界面与探活遍历它，而不是 ModelCaps：`mnemo model ls` 要能列出"这个能力只在 pro 才有"，
// 而 `model test` 也要能探 mcp-remember 这条纯写路径（它不调模型，但确实要 pro）。
func ProCaps() []Capability {
	var out []Capability
	for _, c := range all {
		if c.NeedsPro() {
			out = append(out, c)
		}
	}
	return out
}

// ModelCaps 需要模型的能力（pro 独有）。
func ModelCaps() []Capability {
	var out []Capability
	for _, c := range all {
		if c.Kind.NeedsModel() {
			out = append(out, c)
		}
	}
	return out
}
