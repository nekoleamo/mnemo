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

// Capability 一项能力。
type Capability struct {
	Key     string // 稳定的键（env 开关、文档、status 输出都用它）
	Name    string // 人看的名字
	Kind    Kind
	Default bool   // 默认是否启用
	Note    string // 一句话说明，含"实测收益/代价"这种能据以决策的信息
}

// All 能力总表 —— **加新通道必须在这里登记**。
//
// 排序：先按档位（base 全部在前），再按重要性。
var All = []Capability{
	// ---- base：零模型 ----
	{Key: "fts", Name: "词法召回（FTS + bigram + trigram）", Kind: Lexical, Default: true,
		Note: "主链路；950 精确集 hit@8 895"},
	{Key: "synth-template", Name: "模板问（会话画像 → 模板句）", Kind: Lexical, Default: true,
		Note: "零模型，455/480 会话覆盖"},
	{Key: "synth-doc2query", Name: "合成问（doc2query，离线生成后导入）", Kind: Imported, Default: true,
		Note: "生成用过模型，但**运行时零调用**；377/480 覆盖，复述集主力"},
	{Key: "notes", Name: "笔记层（结论召回）", Kind: Imported, Default: true,
		Note: "w=0.4 + 标识符降权；notes-20 10/10/10"},
	{Key: "page", Name: "页层（人工/抽取式页，成员是会话）", Kind: Derived, Default: true,
		Note: "手写页 w=0.25；hit@k 中性，价值在'点进去能看懂'"},
	{Key: "page-extractive", Name: "抽取式写页（零模型）", Kind: Derived, Default: true,
		Note: "质量 1.80 > 模型写 1.60，0 token / 1.5 s（20 簇）"},
	{Key: "cluster", Name: "会话聚类底座（LSA 坐标，供 page build 用）", Kind: Derived, Default: true,
		Note: "离线 SVD，零模型；**不再作为召回通道**（做过，零收益 §18），只给页提供簇"},
	{Key: "doc", Name: "外部文档层（索引目录文本；命中挂尾，不占排名）", Kind: Derived, Default: true,
		Note: "索引后默认可用：命中挂在真实结果之后（Tail=true），" +
			"全量评测集指标一字不差、延迟 +0~1 ms；提问式查询才挂、inject 永不读（MNEMO_DOC_TAIL=0 可关）。" +
			"独立入口 doc find 命中 8/10；混排（MNEMO_DOC_MODE=mix）会拖累精确集 856→823，别开"},
	{Key: "reflect", Name: "reflect：摆出「当初为什么这么定」的证据（零模型，不生成）", Kind: Derived, Default: true,
		Note: "沿引用链（笔记来源会话 / 页成员会话）取证据；不调模型，每条带引用可核对"},
	{Key: "sync", Name: "跨机器同步（笔记/页/合成问）", Kind: Imported, Default: true,
		Note: "只搬结论层，不搬原始 transcript；5k 条 1.6 MB，重复导入零变化"},

	// ---- pro：需要模型 ----
	{Key: "vector-embed", Name: "embedding 向量召回（本机 0.6B 为现役）", Kind: Model, Default: false,
		Note: "pro 档默认开；复述 60 从 12/21/34 → 17/42/51，主链路 p50 14→40 ms。" +
			"本机只常驻 0.6B（200 MB / 25 ms）；4B 与线上是升级项，见 docs/embedding-选型.md"},
	{Key: "vector-build", Name: "构建会话向量（调 embedding 服务）", Kind: Model, Default: false,
		Note: "离线一次，480 会话约 3.5 分钟"},
	{Key: "rerank-local", Name: "本地 cross-encoder 重排（llama.cpp --rerank，只动头部名次）", Kind: Model, Default: false,
		Note: "默认关（MNEMO_RERANK_URL 留空即完全回滚）；开时头部 20 候选重排，" +
			"20 段 p50 215 ms / p95 290 ms（M3，-ngl 99 -t 8），服务挂了/超时一律放行原顺序。" +
			"paraphrase-60 hit@1 实测见 docs/embedding-选型.md §6.6"},
	{Key: "doc-vector", Name: "文档段向量（doc find 内部两路 RRF）", Kind: Model, Default: false,
		Note: "离线一次 `vector build --kind doc`（5810 段 / 1.5~3 分钟，int8 只占 5.9 MB）；" +
			"查：pro 档下 doc find 自动融合，跨语言问是它唯一的战场；超时/服务不在线静默退回纯 FTS；" +
			"**不进会话召回、不进注入尾部**（主链路预算不动）"},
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
		Note: "只进 reflect 当证据，**不参与召回排名**（所以换模型/重跑都不改变 hit@k）；" +
			"同 (project, subject) 的新事实取代旧事实"},
	{Key: "mcp-remember", Name: "MCP 记忆块写入（agent 把结论写回库，落 pending 笔记）", Kind: ModelOffline, Default: false,
		Note: "**只在 pro 档**：base 档承诺纯读取。写入必须带来源会话，且是 pending（人确认后才进召回）——" +
			"否则 agent 会把自己的误判当历史证据再读回来。登记成 model-offline 只是为了借用档位闸，" +
			"它本身不调模型（所以 `model on/off` 对它没有意义）"},
	{Key: "digest", Name: "周报归纳（把这周的笔记/事实/页编成带引用的一条条要点）", Kind: ModelOffline, Default: false,
		Note: "两段式：喂已落库的**结论**而不是原始 transcript；每条必须带 note:/fact:/page: 引用，落库为 pending 笔记"},
	{Key: "rel-extract", Name: "关系层（两段式：实体之间 4 类闭集关系 + 必带证据）", Kind: ModelOffline, Default: false,
		Note: "**已判否（2026-11-29，四轮实验）：密度 0.31/0.35/0.10/0.28/0.13、精度 71%→38%**，" +
			"瓶颈在素材（卡片是摘要不是断言集）。能力保留作底座，默认关不变；" +
			"关系现在走写时声明（`note rel`，declared 边），不再从摘要里批量抽；" +
			"只在 `ent find --rel` / `ent graph` 出现，不进召回排名"},
	{Key: "note-contradict", Name: "笔记边判「结论相反」（结论的演化关系）", Kind: ModelOffline, Default: false,
		Note: "两段式：只在已有 related 边里挑近邻对判矛盾，判过的写 contradicts / compatible 不再重问。" +
			"不参与召回排序（边先存在，要不要进排名得先量）"},
	{Key: "card-refine", Name: "卡片首屏改写（把流水账改成一句结论）", Kind: ModelOffline, Default: false,
		Note: "**实测负结果**：只写 cards.lead，事实命中 en-facts 11→2/59、en-holdout 31→9/59" +
			"（§88：120 字符一句话必然丢错点；lead 留空 = 用 digest 最好）。能力与两段式管线保留作底座"},
}

// For 返回该档位下可用的能力（pro = base 超集）。
func For(t Tier) []Capability {
	if t == Pro {
		out := make([]Capability, len(All))
		copy(out, All)
		return out
	}
	var out []Capability
	for _, c := range All {
		if !c.Kind.NeedsModel() {
			out = append(out, c)
		}
	}
	return out
}

// Allows 该档位能不能用这项能力。
func Allows(t Tier, key string) bool {
	c, ok := Lookup(key)
	if !ok {
		return false // 没登记 = 不许用（宁可少做，不可悄悄加一条模型路径）
	}
	if c.Kind.NeedsModel() {
		return t == Pro
	}
	return true
}

// Lookup 按 key 查能力。
func Lookup(key string) (Capability, bool) {
	for _, c := range All {
		if c.Key == key {
			return c, true
		}
	}
	return Capability{}, false
}

// ModelCaps 需要模型的能力（pro 独有）。
func ModelCaps() []Capability {
	var out []Capability
	for _, c := range All {
		if c.Kind.NeedsModel() {
			out = append(out, c)
		}
	}
	return out
}
