package retrieve

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/rank"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
	"github.com/nekoleamo/mnemo/internal/vecmath"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// 语义向量路：查询向量化 → 与会话向量做余弦。
//
// **档位铁律（2026-11-24 拍板）**：base 档不调用任何模型（线上或本地都不行），模型只在 pro 档。
// 所以这条路的默认开关 = 库的 tier：`tier=pro` 默认开，`tier=base` 默认关。
// 显式环境变量永远优先（`MNEMO_VECTOR=1/0`），便于临时试/临时关。
//
// pro 档的代价与收益（同一个库实测）：复述 60 条 13/21/34 → 17/36/51，
// 主链路延迟 7/12 ms → 41/61 ms（本机 embedding 20~40 ms/次）。
//
// 三道闸门：
//  1. 档位/显式开关（见 vectorEnabled）；
//  2. 库里真有会话向量（没建就整条路不查，也不会去连服务）；服务不可用时静默降级；
//  3. `MNEMO_VECTOR_MAIN=0` 可退回"只在 fix/orient 用"。
const (
	// VectorMaxBytes 向量全量进内存的上限（按字节而非行数：行数上限会随维度漂移）。
	// 会话向量落盘是 int8（dim+4 字节/行，1024 维 ≈ 1 KB/行）→ 64 MB ≈ 6.5 万行 ≈ 1.3 万会话（4 段/会话），
	// 本机 17k 段 ≈ 18 MB 全量进内存；f32 时代 4 KB/行、17k 段就 70 MB，只能截断。
	VectorMaxBytes = 64 << 20
	vectorDefTop   = 40
	vectorDefMin   = 0.35 // 余弦下限：Qwen3 的相似度普遍偏高，0.35 已能滤掉无关会话
)

// Embedder 查询向量化的最小接口。抽象出来是为了让召回层能被单测打桩，
// 不必在 CI 里起一个 1024 维的模型服务。
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// SetEmbedder 注入 embedding 实现（测试用；生产走环境变量构造的 HTTP 客户端）。
func (r *Recaller) SetEmbedder(e Embedder) { r.emb = e }

// vectorEnabled 三个闸门。
//
// 主链路默认真走向量路（2026-11-24 拍板）。`MNEMO_VECTOR_MAIN=0` 退回老行为（只 fix/orient），
// `MNEMO_VECTOR_FALLBACK=1` 可以只在"词法路饿着"的时候才付这笔钱（见 vectorHits）。
func (r *Recaller) vectorEnabled(mode string) bool {
	// 未设置 = 跟随档位；base 档一律不调模型（线上/本地都不调）
	v := envInt("MNEMO_VECTOR", -1)
	switch v {
	case 0:
		return false
	case -1:
		if !tier.UsableIn(r.tier(), "vector-embed") {
			return false
		}
	}
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "fix" || m == "orient" {
		return true
	}
	return envInt("MNEMO_VECTOR_MAIN", 1) == 1
}

// vectorEligible 向量路的两道门。
//
//  1. **形状门**（`rank.SkipDeep`：精确标识符 / 代码行 / 不像人话三层）：这类查询不走向量。
//     依据（§60）：把向量权重从 2.4 提到 4.0，复述 @1 20→26，但 needles @1 从 669 掉到 419 ——
//     掉的正是这类查询：它们的答案是"逐字命中"，向量只会把"语义相近"的邻近会话拉上来
//     盖掉正确结果。同一道挡板在 `--deep` 上已经验过（§57：挡掉 85% 的 needles，@1 一条不掉），
//     这里只是把同一件事用在向量路上 —— 而且它比 `--deep` 更安全，因为向量路是默认开的。
//  2. **人话门**（`synthEligible`）：不像人话的随机串一律不走 —— 向量空间里永远有最近邻，
//     不给门就是假阳性制造机（950 集里 50 条 nohit 会全变假阳性）。
//
// 两条都是"宁可少走一次向量（等于回到现状），也不要它把对的答案排错"。
func (r *Recaller) vectorEligible(norm, raw string) bool {
	if envInt("MNEMO_VECTOR_GATE", 1) != 1 {
		return true
	}
	if skip, _ := rank.SkipDeep(raw); skip {
		// 英文长问的软放行（`MNEMO_VECTOR_GATE_EN`，默认 1）。
		//
		// 形状门是必要的：关掉它 needles-950 直接从 635 掉到 322、假阳性 0→47 ——
		// 精确查询要的是逐字命中，向量只会把"语义相近"的邻近会话顶上来。
		// 但它对英文描述型长问过严：本机 en-holdout 里 5 条 gold 完全进不了候选池，
		// 查询恰好带 `ECONNREFUSED` / `settings.json` 这类标识符。这类"带标识符的描述句"
		// 允许走向量、但把权重打折（`MNEMO_VECTOR_GATE_EN_W`），两头都不得罪。
		// 关掉整道门（`MNEMO_VECTOR_GATE=0`）能拿到同样的英文增益，代价是精确集崩塌。
		if vectorSoftGate(norm, raw) {
			return true
		}
		return false
	}
	return r.synthEligible(norm)
}

// vectorSoftGate 是否是"形状门本会挡掉、但按英文长问软放行"的查询（用于打折）。
func vectorSoftGate(norm, raw string) bool {
	if envInt("MNEMO_VECTOR_GATE", 1) != 1 {
		return false
	}
	if skip, _ := rank.SkipDeep(raw); !skip {
		return false
	}
	if envInt("MNEMO_VECTOR_GATE_EN", 1) != 1 || !store.IsEnglishQuery(norm) {
		return false
	}
	words := strings.Fields(norm)
	if len(words) < envInt("MNEMO_VECTOR_GATE_EN_WORDS", 6) {
		return false
	}
	// 光看词数不够：错误消息也是"英文多词"（`ERROR: cannot find module 'yaml' at line 42`）。
	// 再要 ≥2 个虚词 —— 自然语言几乎必然带 I/my/did/when/to/the，错误消息与代码串通常没有。
	// 这条是单测逼出来的（vectorgate_test 的契约：精确标识符型查询不该走向量路）。
	stop := 0
	for _, w := range words {
		if orStopwords[trimStopPunct(w)] {
			stop++
		}
	}
	return stop >= envInt("MNEMO_VECTOR_GATE_EN_STOP", 2)
}

// vectorFallbackGate 只在词法候选很少时才走向量路（默认关：主链路本来就是"能不走就不走"）。
func vectorFallbackGate() bool { return envInt("MNEMO_VECTOR_FALLBACK", 0) == 1 }

// vecPrefetch 提前发出去的 embedding 请求。
//
// **为什么要预取**：一次本机 embedding 是 25 ms（p95 35 ms），而词法路本身要 15~44 ms，
// 两者没有数据依赖 —— 串行跑等于把两段时间相加（实测 pro 主链路 p50 41 / p95 102 ms，
// 而 base 是 15/44、embedding 单独是 25/35，正好是"相加"）。预取之后总时间由**较慢的那条**决定。
type vecPrefetch struct {
	ch  chan []float32
	err error
}

// vectorWanted 只看"要不要走向量路"（开关 + 闸门 + 模型在位），不发请求。
func (r *Recaller) vectorWanted(mode, query string) bool {
	if !r.vectorEnabled(mode) || strings.TrimSpace(query) == "" {
		return false
	}
	if !r.vectorEligible(store.Normalize(query), query) {
		return false
	}
	model, err := r.vectorModel()
	if err != nil || model == nil || model.N() == 0 {
		return false
	}
	return r.embedder() != nil
}

// startVectorPrefetch 把查询向量化请求发出去，立刻返回（不等待）。
// 调用方跑完词法路之后用 awaitVectorPrefetch 收结果。
func (r *Recaller) startVectorPrefetch(ctx context.Context, query string, opt Options) *vecPrefetch {
	if !r.vectorWanted(opt.Mode, query) {
		return nil
	}
	// fallback 模式（`MNEMO_VECTOR_FALLBACK=1`）不预取：这条路的卖点就是"词法够用的查询一分钱不花"，
	// 预取等于每个查询都白付一次 embedding（本机 25ms 服务端算力）。饿着时在下面就地请求
	// （vectorHitsPrefetched 的 prefetch=nil 分支已支持），代价是那条查询串行 +25ms。
	if vectorFallbackGate() {
		return nil
	}
	emb := r.embedder()
	p := &vecPrefetch{ch: make(chan []float32, 1)} // 带缓冲：没人收也不会泄漏 goroutine
	timeout := time.Duration(envInt("MNEMO_VECTOR_TIMEOUT_MS", 300)) * time.Millisecond
	go func() {
		ectx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		vecs, err := emb.Embed(ectx, []string{query})
		if err != nil || len(vecs) != 1 {
			p.err = err
			p.ch <- nil
			return
		}
		p.ch <- vecs[0]
	}()
	return p
}

// vectorHitsPrefetched 向量路的会话加分（与合成问/笔记/页同量纲）。
//
// prefetch 非 nil 时复用预取结果（正常路径），nil 时就地请求一次（单测/兜底）。
func (r *Recaller) vectorHitsPrefetched(ctx context.Context, query string, opt Options, prefetch *vecPrefetch, qs *queryState) map[string]float64 {
	out := map[string]float64{}
	if !r.vectorEnabled(opt.Mode) || strings.TrimSpace(query) == "" {
		return out
	}
	// 与合成问/LSA 同一道门：向量空间里永远有"最近邻"，随机串上不给门就是假阳性制造机
	// （实测 950 集里 50 条 nohit 会全部变成假阳性）。
	if !r.vectorEligible(store.Normalize(query), query) {
		return out
	}
	// 权重 2.8（2026-11-25 重扫，见 docs/bench-tuning.md §60）。向量路的候选只拿一个 bonus，
	// 而词法路一条会话常常同时被 2~3 路命中，所以"1 条候选路"的量纲（0.8）在这里等于没生效。
	//
	// 这一轮的扫描是在**装了形状门之后**做的（下面 vectorEligible 的 `rank.SkipDeep`），
	// 新口径（paraphrase-60 / needles-950 / xling-69 / notes-20，排除表同 eval）：
	//   2.4 → 复述 20/44/52 · 950 669/674/674 · 69 67/69/69 · 20 10/10/10
	//   2.8 → 复述 24/42/51 · 950 669/674/674 · 69 67/69/69 · 20 10/10/10  （**默认**）
	//   3.2 → 复述 24/43/51 · 950 669/674/674 · 69 67/69/69 · 20 9/9/10
	//   4.0 → 复述 26/44/51 · 950 669/674/674 · 69 67/69/69 · 20 7/8/9
	//   6.0 → 复述 26/44/51 · 950 669/674/674 · 69 68/69/69 · 20 5/5/5
	// 取 2.8：它是**最后一个 notes-20 一条不掉的点**。再往上复述还有 +2 @1（4.0），
	// 但代价是"笔记当答案"的题掉 3 条 —— 笔记是人确认过的结论，不该被向量挤掉。
	//
	// 没有形状门时：w≥3.0 会让 needles @1 从 669 掉到 613~446（精确查询被"语义相近"的
	// 邻近会话盖掉）。所以**先有门、才有这个数**。
	w := envFloat("MNEMO_PRIOR_VECTOR", 2.8)
	// 英文查询单独提权（`MNEMO_VECTOR_EN_BOOST`，默认 1.0 = 不生效）。
	//
	// 为什么按语言分而不是全局调权重：向量权重与笔记通道在同一条权衡曲线上 ——
	// 2026-11-30 实测把全局权重 2.8→3.2 能换到 en-80 +3 / en-holdout +3，代价是 notes-20 −1；
	// 而把笔记权重同步提上去"补回来"是错觉（en-80 立刻回到 33、needles 635→617）。
	// 英文长问那批漏召（beyond_k 8 条）恰恰是向量通道该负责的，笔记题则几乎都是中文 ——
	// 所以按查询语言切，比在一条曲线上挑点更有意义。
	//
	// 2026-11-30 实测 1.45 是拐点（1.45/1.6/1.8/2.0 同值 = 剩下的漏召已不由权重决定）：
	// en-80 hit@1 37→43、en-holdout 29→34，而 needles/xling/paraphrase/notes、外部集
	// LongMemEval-S（pro 24 题 20/21/23 → 20/21/23）、`bench inject`（40/58）**全部一位不变**。
	if store.IsEnglishQuery(store.Normalize(query)) {
		w *= envFloat("MNEMO_VECTOR_EN_BOOST", 1.45)
	}
	// 软放行进来的（形状门本会挡掉）打折：它们是"带标识符的描述句"，语义信号有用但不如纯描述句可靠。
	if vectorSoftGate(store.Normalize(query), query) {
		w *= envFloat("MNEMO_VECTOR_GATE_EN_W", 0.6)
	}
	if w == 0 {
		return out
	}
	model, err := r.vectorModel()
	if err != nil || model == nil || model.N() == 0 {
		return out
	}
	var qv []float32
	if prefetch != nil {
		qv = <-prefetch.ch // 词法路已经跑完，这里通常立刻返回
	} else {
		emb := r.embedder()
		if emb == nil {
			return out
		}
		timeout := time.Duration(envInt("MNEMO_VECTOR_TIMEOUT_MS", 300)) * time.Millisecond
		ectx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		vecs, err := emb.Embed(ectx, []string{query})
		if err != nil || len(vecs) != 1 {
			return out
		}
		qv = vecs[0]
	}
	if len(qv) != model.K {
		// 服务挂了 / 换模型了 / 超时：静默降级到词法路。向量路是增强，不是依赖。
		return out
	}
	// 同一会话的多段（title/ask/answer）取最大余弦：用"最像的那一段"代表会话
	scored := model.TopSessions(qv, envFloat("MNEMO_VECTOR_MIN", vectorDefMin), envInt("MNEMO_VECTOR_TOP", vectorDefTop))
	if len(scored) == 0 {
		return out
	}
	k := envFloat("MNEMO_RRF_K", rrfK)
	// 长度归一化（`MNEMO_VECTOR_LEN_DAMP`，默认 0 = 关）。
	//
	// 动因：会话向量是**整段一条**，会话越长越像"平均语义"，于是长会话成了万能干扰项 ——
	// 实测 top1 里 >500 事件的会话占 36%，而它们在库里只占 22%（过表达 1.6 倍）。
	// 关掉向量路后这个比例掉到 18%，确认泛化来自这条路，不是词法。
	//
	// ⚠️ **实测负结果（docs/bench-tuning.md §92）：任何阻尼都掉分，默认必须保持 0。**
	//
	//	damp=0    复述 14/18 · en-holdout 29/41
	//	damp=0.05 复述 14/18 · en-holdout 23/41   （@1 −6）
	//	damp=0.1  复述 14/17 · en-holdout 21/36
	//	damp=0.2  复述 12/17 · en-holdout 18/34
	//	damp=0.6  复述  9/16 · en-holdout 14/37
	//
	// 读法：长会话的向量命中**是真信号**（"做这件事"的会话本来就长），
	// 压它等于压答案。与 §18（会话级先验全部有害）、§61（两个冲突消解旋钮都不划算）同族。
	// 旋钮留着是为了换语料时能重扫，不是让你打开它。
	damp := envFloat("MNEMO_VECTOR_LEN_DAMP", 0)
	var evn map[string]int
	if damp > 0 {
		sids := make([]string, 0, len(scored))
		for _, s := range scored {
			sids = append(sids, s.ID)
		}
		if m, err := r.db.EventCountsOf(sids); err == nil {
			evn = m
		}
	}
	// 相似度幅度（`MNEMO_VECTOR_SIM`，默认 0 = 现状纯名次）。
	//
	// 现状只吃名次，把 TopSessions 返回的余弦扔了：「相似度 0.91 的第 2 名」和
	// 「相似度 0.42 的第 2 名」拿一样的分。2026-11-30 在本地英文集上量到这个代价：
	// en-holdout 11 条漏召里 5 条 gold 与 top1 的分差在 0.005 量级 —— 正是名次台阶本身。
	// 1 = 线性乘 cos；2 = 归一化到 (cos-min)/(1-min)（会整体压低向量通道的均值）。
	simMode := envInt("MNEMO_VECTOR_SIM", 0)
	min := envFloat("MNEMO_VECTOR_MIN", vectorDefMin)
	simTop := 0.0
	if len(scored) > 0 {
		simTop = scored[0].Score
	}
	// 余弦留一份给 Confidence（只用于"这条到底有多像"，不参与排序）
	if qs == nil {
		qs = newQueryState() // 旁路/单测：给了就记，没人读也无所谓
	}
	for rank, s := range scored {
		if s.Score > qs.vecSims[s.ID] {
			qs.vecSims[s.ID] = s.Score
		}
		bonus := w / (k + float64(rank+1))
		switch simMode {
		case 1:
			bonus *= s.Score
		case 2:
			if d := 1 - min; d > 0 {
				bonus *= math.Max(0, (s.Score-min)/d)
			}
		case 4:
			// 纯绝对相似度：不除名次。向量 top-k 的长尾里，"第 30 名"和"第 1 名"的余弦常常
			// 只差 0.1（实测本地英文漏召的 gold 是 0.37~0.55，top1 是 0.52~0.67），
			// 而按名次衰减会把 30 名压成 1/30 —— 分数直接掉到候选区之外。
			if d := 1 - min; d > 0 {
				bonus = w * math.Max(0, (s.Score-min)/d) / k
			}
		case 3:
			// 相对幅度：以本次查询的最高余弦为 1，其余按比例衰减。
			// 为什么不直接乘 cos（上面 case 1）：那等于把整条通道的均值压到 cos 量级
			// （实测 en-80 hit@1 37→34、en-holdout 29→24、paraphrase 14→11），
			// 与"降低 MNEMO_PRIOR_VECTOR"同效，而那条路早就量过是掉分的。
			if simTop > 0 {
				bonus *= s.Score / simTop
			}
		}
		if n := evn[s.ID]; n > 200 {
			bonus /= 1 + damp*math.Log10(float64(n)/200.0)
		}
		out[s.ID] = bonus
	}
	return out
}

// embedder 懒构造 HTTP 客户端（只有真用到向量路时才读环境变量）。
func (r *Recaller) embedder() Embedder {
	if r.emb != nil {
		return r.emb
	}
	r.vecOnce.Do(func() {
		cfg := ResolveEmbed(r.db)
		// 没配目标（没有内置默认值）就没有向量路：调用方拿到 nil 客户端后会退到词法路，
		// 不能拿空地址去发请求 —— 那种错误看起来像代码 bug，而不是"你没配"。
		if !cfg.Configured() {
			return
		}
		timeout := time.Duration(envInt("MNEMO_VECTOR_TIMEOUT_MS", 300)) * time.Millisecond
		// pro 档的 embedding 本地/线上都行：本机 llama.cpp 不需要鉴权，
		// 线上 OpenAI 兼容服务（第三方托管服务等）要 Bearer —— key 只从环境变量读，不落库。
		r.emb = vector.New(cfg.URL, cfg.Model, timeout).WithKey(cfg.Key)
	})
	return r.emb
}

// vectorModel 懒加载会话向量（进程内只读一次；重建后重启生效）。
func (r *Recaller) vectorModel() (*store.VectorSet, error) {
	r.vecModelOnce.Do(func() {
		var builtWith string
		r.vecModel, builtWith, r.vecErr = r.db.LoadVectorsByBytes(VectorMaxBytes)
		// 建库时用的模型与当前配置不一致 → 拿新模型算出来的查询向量去比老向量是在比两个空间，
		// 这种"看起来能跑但结果没意义"的情况必须整条路关掉。
		// （表内混着多个模型时 LoadVectorsByBytes 自己就报错 → vecErr 非 nil，同样整路关掉）
		if r.vecErr == nil && builtWith != "" {
			want := ResolveEmbed(r.db).Model
			if builtWith != want {
				r.vecModel, r.vecErr = nil, vecmath.ErrNoModel
			}
		}
	})
	return r.vecModel, r.vecErr
}

// TierName 本次运行的档位（MNEMO_TIER 优先于库 meta），给界面/调试台显示用。
//
// 只读访问器：界面想知道"现在按哪个档位召回"，就别自己再读一遍环境变量 ——
// 那样一旦 Resolve 的优先级改了，界面显示的和实际跑的就不是一回事（本仓最怕这类分叉）。
func (r *Recaller) TierName() string { return string(tier.Resolve(r.tier())) }

// tier 库的档位（懒加载一次）。base = 不调任何模型；pro = 允许调模型（embedding 等）。
//
// 为什么放进召回器而不是每个命令各自读：MCP 常驻进程一次读终身用；
// CLI 每条命令一次，也只是一次 SELECT meta 的代价。
func (r *Recaller) tier() string {
	r.tierOnce.Do(func() {
		v, err := r.db.MetaGet("tier")
		if err != nil || v == "" {
			v = "base"
		}
		r.tierCache = strings.ToLower(strings.TrimSpace(v))
	})
	return r.tierCache
}

// trimStopPunct 去掉词首尾的标点（停用词判定用；写成函数是为了避开 raw string 里的引号地狱）。
func trimStopPunct(w string) string {
	return strings.TrimFunc(w, func(r rune) bool {
		switch r {
		case '.', ',', ':', ';', '!', '?', 0x27, '"', '(', ')', '[', ']', '-':
			return true
		}
		return false
	})
}
