package retrieve

// 排序权重与通道开关的**注册表**：回答"这个系统到底有哪些旋钮、默认值是多少、归哪个通道"。
//
// 为什么要它（架构 review §P2-1）：环境变量一度是唯一生效途径，数字散在十几个文件里，
// 文档里"配置三处"这句话直接失真 —— 真实的配置面是 54 个隐式键。
// 现在键、通道、默认值、说明四件事集中在这里，`mnemo config weights all` 直接打印，
// 并且有一个测试用 go/ast 扫 `envFloat("…")` 的调用点，保证**注册表与代码不会漂移**
// （少登记 = 测试失败；登记了但没人用 = 也是测试失败）。
//
// 默认值**不在这里重复写数值逻辑**，只写"文档里的那一个数"：真正生效的默认值仍在
// 各调用点（`envFloat("MNEMO_PRIOR_NOTE", noteDefaultW)`），由测试比对字面量是否一致。
// 这样"改了调用点忘了改文档"和"改了这个表以为会生效"两种错都会被挡住。

// WeightSpec 一个旋钮。
type WeightSpec struct {
	Key     string `json:"key"`
	Channel string `json:"channel"` // 归哪个通道/子系统
	Default string `json:"default"` // 文档口径的默认值（字面量；常量见调用点）
	Doc     string `json:"doc"`
	Kind    string `json:"kind"` // float | int | string
}

// calibRanges 可校准旋钮的候选值（不在表里的 = 不参与 bench calibrate）。
//
// 为什么放注册表这边而不是继续手写在 cmd/mnemo/calibrate.go：候选值表原本只有 9 个键，
// 手写让它和注册表**只能"包含"、无法保证一致** —— P0 那次事故（calibrate 里三个键名
// 全仓无人读）就是两张表漂移的产物。现在候选值跟旋钮放在同一个文件里，加一个可校准
// 旋钮只改这一处，`TestCalibRangesAreSane` 还会盯着"候选值必须含默认值"。
var calibRanges = map[string][]float64{
	"MNEMO_RRF_K":       {20, 40, 60, 80, 120},
	"MNEMO_PRIOR_SYNTH": {0.4, 0.6, 0.8, 1.0},
	"MNEMO_PRIOR_NOTE":  {0, 0.15, 0.25, 0.4, 0.55, 0.7},
	"MNEMO_NOTE_IDENT":  {0.2, 0.35, 0.5, 0.75, 1.0},
	"MNEMO_PRIOR_PAGE":  {0, 0.1, 0.25, 0.4, 0.55},
	"MNEMO_PRIOR_DOC":   {0, 0.1, 0.25, 0.4},
	// 向量路（pro 档）：复述类唯一的真解，但它也是唯一会"把不相干会话拉进前列"的通道，
	// 所以三个旋钮要一起看 —— 权重、余弦下限、候选数量互相影响。
	"MNEMO_PRIOR_VECTOR": {1.2, 1.6, 2.0, 2.4, 2.8, 3.2, 4.0},
	"MNEMO_VECTOR_MIN":   {0.2, 0.35, 0.45, 0.55},
	"MNEMO_VECTOR_TOP":   {0, 20, 40, 60},
}

// 这三个旋钮**故意不纳入校准**（2026-11-27 逐个量过，见 docs/bench-tuning.md §83）：
// 它们在默认配置下根本不参与打分，放进来只会再演一次"三个死键空转"（校准日志说改了、
// holdout 一动不动）：
//
//	MNEMO_PAGE_MEMBER      只在命中**非 cluster 页**时生效；本机 21 页里 20 张是 cluster
//	                       （召回硬性跳过），剩 1 张人工页 —— 校准面上等于常数。
//	MNEMO_NOTE_OFFPROJECT  只在查询带 project 过滤时生效；`bench eval`/`recall` 默认不带 project。
//	MNEMO_VECTOR_WEAK      只在 `MNEMO_VECTOR_FALLBACK=1` 时生效（默认 0）。
//	                       2026-11-27 试过让它主路也生效（§84），**回滚了**：
//	                       阈值 20/100/250/350 分别把复述 @1 从 25 砍到 18/18/19/19，
//	                       抬到 400（> 复述候选数最大值 388）就变成一条不跳的死闸。
//	                       原因是"词法饿着"与"向量有用"在这份语料上反向：中文复述题
//	                       的候选数 p50 = 201，而 needle/英文题的候选数 p50 = 0~1。
//
// 剩下的两个要变活，同样得先改**行为**（不是把它们塞进校准），且必须先证明不伤全量评测集。

// CalibRangeOf 某旋钮的可校准候选值（没有 = 不参与校准）。
func CalibRangeOf(key string) ([]float64, bool) {
	v, ok := calibRanges[key]
	return v, ok
}

// CalibKeys 可校准的旋钮（按注册表顺序，保证校准日志可复现）。
func CalibKeys() []string {
	var out []string
	for _, w := range weights {
		if _, ok := calibRanges[w.Key]; ok {
			out = append(out, w.Key)
		}
	}
	return out
}

// weights 全部旋钮（按通道分组，顺序即打印顺序）。
var weights = []WeightSpec{
	// ---- 融合 ----
	{"MNEMO_RRF_K", "融合", "60", "RRF 平滑常数（越小越看重头部名次）", "float"},
	{"MNEMO_LANE_COUNT", "融合", "1", "会话聚合路 0 关 / 1 三路都加 / 2 只加中文 bigram", "int"},
	{"MNEMO_LANE_COUNT_W", "融合", "0.3", "会话聚合路的权重（相对主路的比例）", "float"},
	{"MNEMO_LANE_TRGM", "融合", "1", "子串路开关（0 = 只做消融用；删掉它会掉 23 条 needles @1，见 bench-tuning §46）", "int"},
	{"MNEMO_PER_SESSION_TOP", "融合", "1", "每个会话贡献几条分数（1 = 只算最高那条）", "int"},
	{"MNEMO_TIE_RECENCY", "融合", "0", "同分时按时间倒序（实测有害，默认关）", "int"},
	{"MNEMO_PARTIAL_TERMS", "融合", "0", "部分证据准入：3~4 词查询再跑'缺一个词'的子集 AND，命中带折扣权重进池（默认关；多证据题的真值常只含部分词）", "int"},
	{"MNEMO_PARTIAL_W", "融合", "0.25", "部分证据准入的折价权重（相对正路）", "float"},
	{"MNEMO_OR_FALLBACK_EN", "融合", "1", "英文长问的 OR 兜底（召回层：LongMemEval-S hit@1 0→21/60；兜底命中标 weak，自动注入类 mode 默认跳过，注入口径与关掉时一致）", "int"},
	{"MNEMO_OR_MIN_WORDS", "融合", "4", "兜底要求的最少词数（低于它按精确查询处理，避免 error code 这类两词查询兜底）", "int"},
	{"MNEMO_OR_CNT", "融合", "0", "OR 兜底轮的两条会话聚合路：多 2 条 hit@1，但真库 s50 要 +365ms（GROUP BY 全命中集）→ 默认关", "int"},
	{"MNEMO_OR_CAND", "融合", "800", "OR 兜底轮每路候选深度（这一轮不做 bm25 排序，200 等于随机截断：19/20 条漏召的 gold 连 top30 都没进）", "int"},
	{"MNEMO_OR_COVER_GATE", "融合", "1", "英文兜底的会话级实词覆盖闸门（精度：hit@1 2→21/60；关掉只作消融。它治不了弃答）", "int"},
	{"MNEMO_OR_COVER_MIN", "融合", "0.4", "覆盖闸门要求的实词比例（0.4：LME hit@1 27/hit@8 45；0.5 同 hit@1 但 @8 少 2；0.3 起名次明显变差）", "float"},
	{"MNEMO_COV_RERANK_WEAK_ONLY", "融合", "0", "名次重排是否只在第一名是 weak（仅兜底轮支撑）时生效。**2026-12-05 默认改 0**：配合 `TOP1_MAX_COV=0.65`（默认）与事件级覆盖后不再需要它判 inexactness；单关这一项（不配合准入闸）会伤 en-80 hit@1 43→38", "int"},
	{"MNEMO_COV_RERANK_SHORT_EN", "融合", "1", "短英文查询（2~3 词、纯 ASCII，如 `defaultModel settings`）不要求问号也进覆盖重排。2026-12-08 实测：multi-pages hit@1 7→8、hit@3 10→12、MRR 0.61→0.67（base 0.57→0.63）；12~20 词的 en-80/en-holdout 一位不动（它们走问号那条闸），needles 628/638/640→628/640/640", "int"},
	{"MNEMO_COV_RERANK_QONLY", "融合", "1", "名次重排只对带问号的查询生效（本机英文关键词集不带问号，不加这刀会掉 10 条 @1）", "int"},
	{"MNEMO_COV_RERANK", "融合", "1", "名次层重排：头部按会话级实词覆盖重排（只动名次；英文 ≥4 词才启用）", "int"},
	{"MNEMO_COV_RERANK_MIN_WORDS", "融合", "4", "名次重排要求的最少词数", "int"},
	{"MNEMO_COV_RERANK_W", "融合", "1.0", "重排键 = 原分 ×(1-w+w·实词覆盖)；1 = 只看覆盖（会伤答案不复述问句的会话）", "float"},
	{"MNEMO_COV_RERANK_TOP", "融合", "20", "名次重排只看头部多少名", "int"},
	{"MNEMO_COV_RERANK_EVENT", "融合", "1", "名次重排的覆盖口径：1 = 按「单条事件内的最大覆盖」算（默认；超大会话不再因为含所有词而占便宜）；0 = 会话级 union", "int"},
	{"MNEMO_COV_RERANK_IDF", "融合", "0", "名次重排的覆盖度是否按词稀有度加权（df 在头部窗口里算）：泛词几乎不贡献分数，专治「通用会话占满常用词」", "int"},
	{"MNEMO_COV_RERANK_SIZE_P", "融合", "0", "名次重排的会话长度归一强度（0 = 关）：cov *= (头部窗口中位数事件数/该会话事件数)^p。事件级覆盖取「n 条事件的最大值」，n 越大最大值天然越高 —— 这是统计偏差不是相关度。**试过不划算**（2026-12-05 en-80 扫 p=0.1/0.2/0.3：42→40/41/38，只有 0.2 保平不涨）；同一天真正的根因是 evCovMax 跨查询串味（已修）", "float"},
	{"MNEMO_COV_RERANK_TOP1_MAX_COV", "融合", "0.65", "名次重排的准入闸：只有第一名的覆盖低于它才重排（0 = 不设闸）。用来只吃「第一名只沾到部分问句」的多跳题，避开关键词查询被重复度顶掉", "float"},
	{"MNEMO_COV_RERANK_MIN_COV", "融合", "0", "名次重排的覆盖信号闸：头部最大覆盖低于它就不重排（覆盖全是噪声时不动）。只吃「词真的出现在语料里」的多跳题", "float"},
	{"MNEMO_COV_RERANK_GATE", "融合", "0", "名次重排的闸门：1 = 只在第一名没有精确词法支撑（fts/cjk/trgm）时重排（比 WEAK_ONLY 更贴合多跳题；实测 cat1 hit@1 +10~25，见评测报告 §7.2）", "int"},
	{"MNEMO_COV_RERANK_MIN_GAIN", "融合", "0", "名次重排的增益闸：头部最佳覆盖比当前第一名高出该量才重排（0 = 不设闸）。用来只吃多跳题的大增益、避开 en-80 那种噪声级差异", "float"},
	{"MNEMO_MULTIHOP_TERM_MIN_DF", "融合", "0", "多跳词频闸门（P3）：全库 df ≥ 它的查询实词算泛词（默认 0 = 关，不查全库；>0 才在覆盖重排前做全库 LIKE 统计，仅实验/诊断路径）", "int"},
	{"MNEMO_MULTIHOP_TERM_W", "融合", "0", "多跳词频闸门里泛词的覆盖权重（0 = 完全不算，只按稀有词算覆盖；只在 MNEMO_MULTIHOP_TERM_MIN_DF > 0 时有意义）", "float"},
	{"MNEMO_TEMPORAL_RERANK", "融合", "0", "时间方向重排（P5）：查询带 first/earliest/last/latest/最近 等时间词时按会话 started_at 重排（默认 0 = 关；建议配合 recall --as-of）", "int"},
	{"MNEMO_COV_SCORE_W", "融合", "0.5", "覆盖率**打分**：头部会话分 ×=(1-w+w·实词覆盖)。2~4 个实词、不带问号的英文查询才生效（multi-pages R@8 0.91→0.95，八套集+两套注入零回归；w=0.15 只到 0.94，0.7 到 0.96）。设 0 = 完全回滚", "float"},
	{"MNEMO_COV_SCORE_TOP", "融合", "40", "覆盖率打分只看头部多少名（sessionCoverage 的成本与命中条数成正比；40 条约 +10 ms）", "int"},
	{"MNEMO_COV_SCORE_MAX_TERMS", "融合", "4", "覆盖率打分的实词上限（5 词以上交给名次重排；长会话天然占便宜）", "int"},
	{"MNEMO_COV_LANE_W", "融合", "0", "会话级覆盖 lane 的折价分（0 = 关）。按「会话里出现过几个实词」直接建候选，专治词散在不同事件的真值；**实测是打平的**（R@8 0.95 没动、hit@1 会掉），见 bench-tuning §132", "float"},
	{"MNEMO_COV_LANE_MAX", "融合", "64", "覆盖 lane 的规模闸：最稀有词的全库会话数超过它就不做（泛词查询的覆盖满分会话占全库 22%~63%，词面没区分度）", "int"},
	{"MNEMO_COV_LANE_MIN", "融合", "0.5", "覆盖 lane 的最低覆盖比例（0.5 = 至少命中一半实词）", "float"},
	{"MNEMO_RERANK_URL", "融合", "", "本地 cross-encoder 重排端点（llama.cpp `--rerank`）；留空 = 通道关闭（完全回滚）。只动头部名次，失败一律放行原顺序", "string"},
	{"MNEMO_PAGE_EXPAND", "融合", "1", "页通道：查询命中页时把该页成员会话补进头部。**默认开**（2026-12-01 拍板）：词数闸 2 + 边际闸 2 下 multi-pages R@8 0.63→**0.92**，八套集+两套注入零回归", "int"},
	{"MNEMO_PAGE_EXPAND_KEEP", "融合", "2", "页通道插入点（保留前几名不动）", "int"},
	{"MNEMO_PAGE_EXPAND_MARGIN", "融合", "2", "页通道的边际闸：最佳页要比次佳页多命中这么多词才补（默认 2；平分=不知道该信哪个页，实测它把 en-80/en-holdout 的回归按住了）", "int"},
	{"MNEMO_PAGE_EXPAND_MIN_TERMS", "融合", "2", "页通道的词数闸：查询至少有这么多词落在页的 question+keywords 里才补（默认 2；配合 MARGIN=2 零回归，R@8 0.83）", "int"},
	{"MNEMO_RERANK_TOPN", "融合", "20", "重排只看头部多少名（20 段 p50 215 ms / p95 290 ms，M3）", "int"},
	{"MNEMO_RERANK_INJECT_TOPN", "融合", "0", "注入路径的重排段数（0 = 关，实测就是负的：5 段挑 3 时事实命中 24→22、会话 45→42；英文问句 + 中文片段是 cross-encoder 最弱的用法。留着当实验起点，别默认开）", "int"},
	{"MNEMO_RERANK_REMOTE", "融合", "0", "重排地址不是本机时是否允许外发（0 = 只允许 127.0.0.1/::1/localhost）。请求体是**用户原句 + 会话标题 + 命中片段**（≤20 段 × 240 B），等于工作日志出机器 —— 所以默认拦死：非本机且未显式开启时**一个包都不发**，重排静默放行原顺序（doctor 报“被拦”）", "int"},
	{"MNEMO_RERANK_TIMEOUT_MS", "融合", "600", "单次重排超时；超时放行原顺序（召回是每轮都跑的路径）", "int"},
	{"MNEMO_RERANK_DOC_BYTES", "融合", "240", "送去重排的每段字节上限。**240 是这条曲线的峰**（120/180/300/480 四档 @1 23→20/21/22/20，§134）；延迟随字节线性涨（200 字/段 ≈45 ms）", "int"},
	{"MNEMO_RERANK_TEXT", "融合", "snippet", "重排文本来源：snippet = 标题+命中片段（默认）；card / card+snippet = 换成会话卡结论骨架。**实测强负**（同 240 B 下 @1 23→6、@3 25→14，§134），连同 A2 一起把“重排送什么都救不了”这条线封了", "string"},
	{"MNEMO_RERANK_GATE", "融合", "lex", "重排闸门：lex = 首名有任何词法路命中就不重排（默认，零回归）；trgm = 只有子串命中才跳过（paraphrase @1 +7，但 xling −1、p95 360ms）", "string"},
	{"MNEMO_RERANK_LANG", "融合", "zh", "重排只对中文查询生效（英文查询在中文语料上 cross-encoder 会伤害名次：en-holdout −11）；any = 全语言", "string"},
	{"MNEMO_NOTE_STATE_TAG", "召回", "0", "机器自动接受的笔记（state=provisional）在注入块里加 `(待核)` 前缀（默认关）。它按定义不改排序与命中，只多几个字节：开着是拿注入预算换\"模型能分辨人核过没有\"", "int"},
	{"MNEMO_FAMILY_EXPAND", "召回", "1", "家族通道：命中会话所归属的家族（父 / 子 / 兄弟各一跳）整块提到头部；只动名次名额，不改候选池。父会话常只留了派活记录、词法上匹配不上要问的东西，而答案压在子会话里 —— 八套集里只有 `wf-multihop` 动（R@8 0.13→0.43），其余七套逐位不动", "int"},
	{"MNEMO_FAMILY_EXPAND_SEEDS", "召回", "20", "家族种子只看前几名的候选去展开（实测 8/10/20/40：R@8 0.33/0.33/0.43/0.43，取 20 = 曲线到顶而候选扫描量最小）", "int"},
	{"MNEMO_FAMILY_EXPAND_MIN_IN", "召回", "3", "结构证据门槛：族里至少有几条**自己就进了候选**才整族提升。1/2 会把 multi-pages 的正确成员挤出前 8（min_in=1 时 R@8 0.58→0.48、hit@1 7→5），取 3 零回归", "int"},
	{"MNEMO_FAMILY_EXPAND_KEEP", "召回", "2", "插入点：保留前几名不动，家族成员补在它们后面（与页通道同构：头部前两名是“这条会话自己真的回答了”的硬证据）", "int"},
	{"MNEMO_FAMILY_EXPAND_MAX", "召回", "6", "每个家族最多补几条（0 = 关；一次 wf.dev-review 有 3~6 路子会话，取 6 = 一族能整块进榜而不裁掉自己的尾巴）", "int"},
	{"MNEMO_FAMILY_SKIP_SOURCES", "召回", "pi", "家族通道挡在外面的来源（逗号分隔，默认 pi；显式设空串 = 一条都不挡，A/B 用）：pi 的派活子会话（兜底裁决 / subagent）标题几乎逐字重复，会互相凑够 MIN_IN 把真值挤出前 8。2026-12-08 实测：活库快照 wf-multihop R@8 0.08→0.28、hit@8 1→5，关掉整条通道只有 0.10", "string"},
	{"MNEMO_SNIPPET_EVENTS", "召回", "3", "MCP `memory_search` 每条命中给几条**正文**（该会话最近几条散文事件，最多前 3 条命中）。默认 **3**（0 = 回到老行为：只有 top-1 一条正文，且那条是**命中事件**）。实测（bench-tuning §151 + Plan 12 号段扫参）：期望事实出现在返回文本里的比例 0/60 → 40/60，单次 recall 实测 max 4092 B（最坏 3 命中×3 事件×600 B ≈ 5.4 KB，超 4096 由字节兜底整行裁掉后几条命中正文）", "int"},
	{"MNEMO_SNIPPET_BYTES", "召回", "600", "上面每条正文的字节上限，**钳在 [80, 1800]**（低于 80 按 80、高于 1800 按 1800；上界来自 SQL 侧一次只取这么多字节，超出的部分接不上）", "int"},
	{"MNEMO_WEAK_INJECT", "注入", "0", "允许 weak 命中（只有 OR 兜底轮支撑）进自动注入类 mode；默认关，开了弃答注入率回到 88%", "int"},
	{"MNEMO_OR_W", "融合", "0.3", "OR 兜底轮的权重（等权时 200 条兜底候选会挤掉唯一一条精确命中：en-80 hit@1 40→2）", "float"},

	// ---- 先验 ----
	{"MNEMO_PRIOR_TITLE", "先验", "0.04", "标题命中的加分（§96：判据是「整句查询出现在标题里」，复述查询下恒不成立 → 实测 0.04→0.2 全量评测集一字不变）", "float"},
	{"MNEMO_PRIOR_PATH", "先验", "0.02", "代表事件带路径的加分（§96：判据是「整句查询出现在路径里」，实测 0.02→0.1 全量评测集一字不变）", "float"},
	{"MNEMO_PRIOR_TURN", "先验", "0", "普通轮次的加分（实测无益，默认关）", "float"},
	{"MNEMO_PRIOR_TOOLCALL", "先验", "0", "工具调用事件额外加分（默认关：工具片段信息密度低）", "float"},
	{"MNEMO_PRIOR_MATCHES", "先验", "0", "命中事件数的加分（默认关，靠 lane 名次已足够）", "float"},
	{"MNEMO_PRIOR_RECENCY", "先验", "0", "近因加分（默认关：会整体偏向今天，见 bench-tuning）", "float"},
	{"MNEMO_PRIOR_RECENCY_HALF", "先验", "30", "近因半衰期（天）", "float"},
	{"MNEMO_PRIOR_TITLE_LANE", "先验", "1.0", "标题伪文档通道在重排里的权重（0 = 关；只服务纯中文长问句。等权时复述 @1 12→23）", "float"},
	{"MNEMO_TITLE_LANE_GATE", "先验", "1", "标题伪文档的查询类闸门（1 = 只在纯中文长问句上启用；0 关掉会让精确集 −192，仅作消融）", "int"},
	{"MNEMO_TITLE_LANE_TOP", "先验", "20", "标题通道自己的候选上限（@1 精度约 1/3，只交头部几条给重排）", "int"},
	{"MNEMO_TITLE_RERANK_TOP", "先验", "20", "标题通道重排前多少名（只动头部；伪 id 不动位）", "int"},
	{"MNEMO_PRIOR_SYNTH", "先验", "0.8", "模型合成问命中权重（调 1.2 复述 +1 但精确集 −4，互斥；见 docs/方法-评测与调参.md）", "float"},
	{"MNEMO_PRIOR_SYNTH_EN", "先验", "2.4", "英文关键词通道（source=doc2query-en；只对英文查询生效，短语命中比 bigram 重叠强）", "float"},
	{"MNEMO_PRIOR_TEMPLATE", "先验", "0.2", "模板合成问命中权重", "float"},

	// ---- 笔记层 ----
	{"MNEMO_PRIOR_NOTE", "笔记", "0.4", "笔记通道权重（0 = 关）", "float"},
	{"MNEMO_NOTE_ORPHAN_W", "笔记", "0.5", "来源会话已不在的笔记的权重（0 = 整条不进候选；0.5 = 默认，信一半）。" +
		"孤儿往往结论对、只是原话找不回来，所以不设 0（设 0 就是拿“核不了”当“错了”）；跨机同步来的笔记不算孤儿" +
		"（`notes.source_foreign`，v19 起）。实测：0 时 8 套召回集零损伤、3 条孤儿结论 3/3→0/3", "float"},
	{"MNEMO_NOTE_AGE_W", "笔记", "0", "结论年龄降权强度（0 = 关；w 时分数乘 (1-w)+w·0.5^(天数/半衰期)；只对非 pinned、updatedAt 会刷新的结论生效）", "float"},
	{"MNEMO_NOTE_AGE_HALF", "笔记", "180", "结论年龄降权的半衰期（天）：过这么久没动过就剩一半。只在 `MNEMO_NOTE_AGE_W` > 0 时有意义", "int"},
	{"MNEMO_DECAY_ANCHOR", "笔记", "updated_at", "时间衰减锚点（P2）：updated_at（默认，历史口径）| verified_at（优先上次核验时间，未核验 0 时回退 updated_at）", "string"},
	{"MNEMO_NOTE_IDENT", "笔记", "0.35", "查询含路径/标识符时笔记整体降权", "float"},
	{"MNEMO_NOTE_PROJ_BONUS", "笔记", "0", "同项目笔记的**加法**偏向。**实测负结果，别开**：+0.02 就让 needles 630→619、paraphrase 23→15（笔记被抬到精确答案前面）", "float"},
	{"MNEMO_NOTE_OFFPROJECT", "笔记", "0.75", "其它项目笔记的降权（0.75 = 2026-12-01 定档：notes-20 10/10/10、跨项目易混集保留大部分收益；1.0 = 不降权会丢跨项目名次）", "float"},
	{"MNEMO_NOTE_MIN", "笔记", "0.06", "笔记进结果的最小余弦", "float"},
	{"MNEMO_CONF_MIN", "融合", "0", "弃答闸门：命中置信度（词法覆盖 vs 向量余弦取大）低于它就不返回（0 = 关）。把 Score 当成「有多像」是错的（实测答案与弃答的 top1 分完全相同），这个字段才是真判据", "float"},
	{"MNEMO_FACT_VERIFY_MODE", "核验", "off", "事实级核验（P0）：off 关（默认，零额外 SQL）/ annotate 只标 Hit.HasActiveFact / filter 再丢掉无 active 事实支撑的真实会话命中", "string"},
	{"MNEMO_ANSWER_GATE", "核验", "0", "注入块答案存在性自检（仅诊断：1 = inject --json/stderr 报 pass/weak；不改注入文本、不触发召回、不当闸门）", "int"},
	{"MNEMO_ANSWER_GATE_CONF", "核验", "0.8", "自检置信度阈值：非尾部命中里有一条 Confidence ≥ 它（或有 active 事实支撑）即 pass", "float"},
	{"MNEMO_NOTE_GATE", "笔记", "1", "随机串门（1 = 不像人话就不查笔记层）", "int"},
	{"MNEMO_NOTE_GATE_MIXED", "笔记", "1", "语言闸认不认中英混排短问句（`为什么 contextdb 退役`）；只对显式放宽的入口（reflect）生效", "int"},
	{"MNEMO_PRIOR_IMPORTANCE", "笔记", "0", "importance 进排序的强度（0 = 只做同分 tie-break；w 时笔记分乘 (1-w)+w·importance；**故意不进校准表**：没量出收益前不让校准器自己开它）", "float"},
	{"MNEMO_NOTE_REL_W", "笔记", "0.9", "关系通道：声明对端的分数 = 源分 × W（0 = 关）。**2026-11-30 过门后默认为 0.9**：固定题集 20 对 → 救回 8、变差 0、p=0.0078；八套集零损伤、反例集不变、延迟 +0~4 ms。`_GATE=1` 可退回“只在词法饿着时生效”", "float"},
	{"MNEMO_NOTE_REL_GATE", "笔记", "0", "关系通道的“词法饿着才开”门（1 = 开）。**默认 0 是因为那个判据本身坏了**：st.Cands 的 fts/cjk 是截断后的池大小（200），有任意命中就是 200，门永远拦住", "int"},
	{"MNEMO_NOTE_REL_CAP", "笔记", "0.9", "关系通道：带进来的对端分数上限 = 当前最高分 × CAP（防它抢第一名）", "float"},
	{"MNEMO_NOTE_REL_KINDS", "笔记", "supersedes,depends_on", "关系通道纳入的声明类型（related/contradicts 不参与排名：前者是相似度第二遍，后者有专门的提示通道）", "string"},
	{"MNEMO_NOTE_CONFLICT", "笔记", "1", "命中笔记时附带「结论相反」的声明对端（1 = 带；0 = 关）。**只收 declared 边**：模型判的矛盾不进注入", "int"},

	// ---- 引用链 ----

	// ---- 页层 ----
	{"MNEMO_PRIOR_FACT", "事实", "0.3", "结论行（R1b）：只给**已命中会话**补一条它自己的结论（不引入新会话）。默认 0.3 = 开；设 0 = 完全回滚（连 embedding 都不发）。过门实测：注入会话命中 45/58 不动、结论来自真值会话 13/58（精度 50%）、字节 +25 B（§140）。注意：R1 的“用语义捞全库结论”判负（§139，45→43）", "float"},
	{"MNEMO_FACT_DEBUG", "事实", "0", "结论行诊断（1 = 打印每条结论行的挑句分数与候选长度）（不参与 calibrate）", "int"},
	{"MNEMO_FACT_MIN", "事实", "0.6", "事实进结果的最小余弦。扫 0.6/0.65/0.7/0.75 → 真值会话 12/7/5/1 条，提高阈值并不提高精度（余弦分不开“对会话的结论”和“像的结论”）（不参与 calibrate）", "float"},
	{"MNEMO_FACT_TOP", "事实", "3", "结论行只补头部几条会话（默认 3：与注入展示条数一致；后面的连摘要都没有）（不参与 calibrate）", "int"},
	{"MNEMO_PRIOR_PAGE", "页", "0.25", "页通道权重（0 = 关）", "float"},
	{"MNEMO_PAGE_IDENT", "页", "0.35", "含标识符时页降权", "float"},
	{"MNEMO_PAGE_MEMBER", "页", "0.3", "页成员会话共享的分数比例", "float"},
	{"MNEMO_PAGE_OFFPROJECT", "页", "0.6", "其它项目页的降权", "float"},
	{"MNEMO_PAGE_MIN", "页", "0.08", "页进结果的最小覆盖率", "float"},
	{"MNEMO_PAGE_GATE", "页", "1", "随机串门", "int"},

	// ---- 会话卡 ----
	{"MNEMO_PRIOR_CARD", "会话卡", "0", "卡通道权重（默认 0：实测是 tradeoff 而非升级，见 bench-tuning §45）", "float"},
	{"MNEMO_CARD_IDENT", "会话卡", "0.6", "含标识符时卡降权", "float"},
	{"MNEMO_CARD_OFFPROJECT", "会话卡", "0.6", "其它项目卡的降权", "float"},
	{"MNEMO_CARD_MIN", "会话卡", "0.1", "卡进结果的最小覆盖率", "float"},
	{"MNEMO_CARD_GATE", "会话卡", "1", "随机串门", "int"},
	{"MNEMO_CARD_WEAK", "会话卡", "20", "只在事件候选少于这个数时才算卡路", "int"},

	// ---- 文档层 ----
	{"MNEMO_PRIOR_DOC", "文档", "0", "文档混排权重（默认 0：文档只挂尾部）", "float"},
	{"MNEMO_DOC_MODE", "文档", "tail", "tail = 命中挂尾部 / mix = 进主排名（会拖累精确集）", "string"},
	{"MNEMO_DOC_TAIL", "文档", "1", "注入是否带文档尾（默认开，注入里实际不渲染）", "int"},
	{"MNEMO_DOC_TAIL_N", "文档", "3", "尾部挂几条", "int"},
	{"MNEMO_DOC_IDENT", "文档", "0.35", "含标识符时文档降权", "float"},
	{"MNEMO_DOC_PATH", "文档", "0.25", "文档路径命中查询的加分", "float"},
	{"MNEMO_DOC_MIN", "文档", "0.05", "文档段进结果的最小覆盖率", "float"},
	{"MNEMO_DOC_GATE", "文档", "1", "随机串门", "int"},
	{"MNEMO_DOC_IDENT_GATE", "文档", "1", "含标识符时不查文档层", "int"},

	// ---- 向量 ----
	{"MNEMO_PRIOR_VECTOR", "向量", "2.8", "向量路权重（§60：2.8 是 notes-20 一条不掉的最后一点）", "float"},
	{"MNEMO_VECTOR", "向量", "按档位", "开/关向量召回（覆盖 tier）", "int"},
	{"MNEMO_VECTOR_MAIN", "向量", "1", "向量路进主链路（1 = 默认走；0 = 退回只在 fix/orient）", "int"},
	{"MNEMO_VECTOR_GATE_EN", "向量", "1", "形状门对英文长问软放行（带标识符的描述句也走向量）", "int"},
	{"MNEMO_VECTOR_GATE_EN_WORDS", "向量", "6", "软放行要求的最少词数", "int"},
	{"MNEMO_VECTOR_GATE_EN_STOP", "向量", "2", "软放行要求的虚词个数（错误消息/代码串也是英文多词，靠这条排掉）", "int"},
	{"MNEMO_VECTOR_GATE_EN_W", "向量", "0.6", "软放行查询的向量权重折扣（不如纯描述句可靠）", "float"},
	{"MNEMO_VECTOR_EN_BOOST", "向量", "1.45", "英文查询的向量权重倍率（全局调权重会与笔记抢位：3.2 让 notes-20 −1；按语言切 en-80 +6/en-holdout +5 且其余全不变）", "float"},
	{"MNEMO_VECTOR_SIM", "向量", "0", "向量 bonus 是否保留相似度幅度（0=纯名次；1=乘 cos；2=归一化；3=相对最高余弦；4=绝对相似度不除名次）", "int"},
	{"MNEMO_VECTOR_MIN", "向量", "0.35", "向量命中最小余弦", "float"},
	{"MNEMO_VECTOR_TOP", "向量", "0", "向量路取前几个（0 = 按预算）", "int"},
	{"MNEMO_VECTOR_WEAK", "向量", "20", "词法候选少于这个数时才补向量（fallback 模式）", "int"},
	{"MNEMO_VECTOR_FALLBACK", "向量", "0", "只在词法饿着时才调 embedding（且不预取：省掉每查询一次 embedding）", "int"},
	{"MNEMO_VECTOR_ON_WEAK", "向量", "1", "fallback 模式下：候选全是 weak（仅 OR 兜底支撑）时也走向量 —— 否则兜底一开、向量路永不触发", "int"},
	{"MNEMO_VECTOR_GATE", "向量", "1", "随机串门（0 = 关掉人话门，不推荐）", "int"},
	{"MNEMO_VECTOR_TIMEOUT_MS", "向量", "300", "单次 embedding 超时（毫秒）", "int"},
	{"MNEMO_VECTOR_LEN_DAMP", "向量", "0", "长度归一化：>200 事件的会话按 log 衰减向量 bonus（**§92 实测负结果，别开**：damp=0.05 就 en-holdout −6 @1）", "float"},
	{"MNEMO_VECTOR_RERANK", "向量", "0", "只做重排（不引入新会话；§61 负结果：复述 24→12）", "int"},
	{"MNEMO_VECTOR_NOTE_DAMP", "向量", "0", "命中笔记时会话侧 bonus 乘数（0=不衰减；§61：最多 +1 条，不划算）", "float"},

	// ---- 环境 ----
	{"MNEMO_EMBED_URL", "环境", "按库", "embedding 端点覆盖", "string"},
	{"MNEMO_EMBED_MODEL", "环境", "按库", "embedding 模型名覆盖", "string"},
	// 旧条目 MNEMO_EMBED_KEY 改由 embed_key_env 解析后再 getenv(cfg.KeyEnv)，不再有字面量 getenv 调用；
	// 键名仍在 docs/环境变量.md 与默认值里可查（TestRegistryCoversCode 要求注册表 ⊆ 字面量调用点）。
	{"MNEMO_EMBED_KEY_ENV", "环境", "按库", "换成读哪个环境变量取 embedding key（优先于库里的 embed_key_env；两者都没配时用 MNEMO_EMBED_KEY）", "string"},
}

// Weights 返回旋钮注册表（调用方只读，别改切片内容）。
func Weights() []WeightSpec { return weights }

// WeightSpecOf 按 key 取一条（没有返回零值 + false）。
func WeightSpecOf(key string) (WeightSpec, bool) {
	for _, w := range weights {
		if w.Key == key {
			return w, true
		}
	}
	return WeightSpec{}, false
}
