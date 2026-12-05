// 本地 cross-encoder 重排通道（可选、pro 档、默认关）。
//
// 为什么要有它：排序是这一轮剩下的最大瓶颈（paraphrase-60 里 27/28 题的正确会话已经
// 进了前 8，14 题在第 1 —— 池里都有、名次不对）。本地 reranker 之前试过一次被判死：
// llama.cpp 逐对串行，20 文档 12.4 s，进不了主链路（docs/embedding-选型.md §6.5）。
//
// 2026-11-30 重测：同一个 GGUF、同一个 llama.cpp，只是把服务参数改成
// `-ngl 99 -t 8 -np 32 -b 16384 -ub 4096 -fa on`（原来 `-ngl 0 -t 4 -np 2`），
// 20 段从 32 s 掉到 **215 ms p50 / 290 ms p95** —— 原来的结论是"运行时没配好"，
// 不是"本地 cross-encoder 不可用"。
//
// 纪律照抄标题通道（见 retrieve.go 里 rerankByTitleLane 的注释）：
//   - **只动名次**：不碰 Hit.Score、不碰候选集、不增不减；
//   - **只动头部**：只重排前 K 名（默认 20），后面的顺序原样；
//   - **失败一律放行**：服务没起/超时/返回垃圾 → 原顺序返回，绝不阻塞召回；
//   - **pro 档 + 显式开**：默认关，`MNEMO_RERANK_URL` 留空即完全回到现状。
package retrieve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
)

// errRerankShape 重排服务回的形状不对（段数/下标对不上）→ 放行原顺序。
var errRerankShape = errors.New("rerank: 返回的段数与请求不符")

// rerankDegraded 本次进程里"重排失败/超时 → 静默放行原顺序"的次数。
//
// 为什么要数（2026-12-01 实测踩到）：服务被前面的评测灌满时，paraphrase 会从 23/25/27
// 掉到 **20/24/27、p95 649 ms** —— 看起来像"改了参数变差"，其实是重排超时整批降级。
// 静默放行是**对的**（召回是每轮都跑的路径，不能被增强通道拖死），但**必须可见**，
// 否则每个看数字的人都会把"服务忙"读成"算法差"（纪律 #2 的量化版）。
var rerankDegraded atomic.Int64

// RerankDegraded 本次进程里重排降级的次数（bench eval / inject 用它标注"这组数字不可信"）。
func RerankDegraded() int64 { return rerankDegraded.Load() }

// ResetRerankDegraded 每轮评测开始前清零（跨集累计没有意义）。
func ResetRerankDegraded() { rerankDegraded.Store(0) }

// RerankURL 重排服务地址（空 = 通道关闭）。llama.cpp 的 `--rerank` 端点形状：
// 请求 {"query":…, "documents":[…]}，回 {"results":[{"index":0,"relevance_score":…},…]}。
func rerankURL() string { return strings.TrimSpace(os.Getenv("MNEMO_RERANK_URL")) }

// rerankRemoteBlocked 本次进程里"重排地址是远端、但没显式开启外发"被拦下的次数。
//
// 为什么要有这个拦截（2026-12-05）：重排请求体里是**用户原句 + 会话标题 + 命中片段**——
// 那等于把工作日志发出去。而地址只是一个环境变量：脚本、CI、别人的 dotenv 都可能随手带过来。
// 光在文档里写"别指向远端"挡不住真实故障模式，所以代码里拦：默认只允许本机地址。
var rerankRemoteBlocked atomic.Int64

// RerankRemoteBlocked 本次进程里因"远端未开启外发"被拦的次数（doctor / bench 用它说清口径）。
func RerankRemoteBlocked() int64 { return rerankRemoteBlocked.Load() }

// ResetRerankRemoteBlocked 每轮评测开始前清零。
func ResetRerankRemoteBlocked() { rerankRemoteBlocked.Store(0) }

// errRerankRemoteBlocked 远端地址且 `MNEMO_RERANK_REMOTE` 没开：不发请求、放行原顺序。
var errRerankRemoteBlocked = errors.New("rerank: 远端地址被拦（要外发请显式设 MNEMO_RERANK_REMOTE=1）")

// RerankIsLocal 重排地址是不是"不离机"的地址。
//
// 宽松与严格的分界：只有 `localhost` 与**回环 IP**（127.0.0.0/8、::1）算本机。
// 其他一切（域名、*.local、局域网 IP、解析不出来的串）一律按远端 —— 宁严不松：
// DNS 可以把任何名字指到任何地方，误判成"本机"就是静默外发。
func RerankIsLocal(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// RerankRemoteAllowed 现在这个地址能不能发请求（本机永远可以；远端要显式开关）。
func RerankRemoteAllowed(rawURL string) bool {
	if RerankIsLocal(rawURL) {
		return true
	}
	return envInt("MNEMO_RERANK_REMOTE", 0) == 1
}

// rerankTopN 只重排前 N 名（默认 20）。为什么是"头部"：全量重排的延迟与收益不成比例，
// 而 hit@8 只看前 8 —— 前 20 名足够覆盖"池里有、名次不对"那一类。
func rerankTopN() int { return envInt("MNEMO_RERANK_TOPN", 20) }

// injectRerankTopN 注入路径的重排段数（默认 0 = 不开）。
//
// 为什么单独一个旋钮：注入只展示 limit 条（默认 3），而作价用的候选在 `bench inject` 里
// 只有 0 条落前 3、**5 条落在 4~6 名**（bench-tuning §129.9）。想吃到那 5 条，
// 必须先把候选多取几段、重排后再取前 limit 条 —— 这是注入侧**唯一**未试过的杠杆
// （limit / min-score / 预算 / 取段四个旋钮实测全零）。
//
// 成本：每段 ~36 ms，5 段 ≈ 110~180 ms/轮，仍在注入的 300 ms 预算内。
func injectRerankTopN() int {
	if v := envInt("MNEMO_RERANK_INJECT_TOPN", 0); v > 0 {
		return v
	}
	return 0
}

// rerankTimeout 单次重排的超时（默认 600 ms）。超时就放行原顺序 ——
// 召回是每轮/每个工具调用都要跑的路径，宁可这次不重排，也不能把 p95 拖到秒级。
func rerankTimeout() time.Duration {
	return time.Duration(envInt("MNEMO_RERANK_TIMEOUT_MS", 600)) * time.Millisecond
}

// rerankOn 通道是否可用：地址非空 + 档位是 pro（步骤与向量路同一条铁律：
// base 档不调任何模型）。
func (r *Recaller) rerankOn() bool {
	return rerankURL() != "" && tier.UsableIn(r.tier(), "rerank-local")
}

// rerankLangOK 查询语言闸门（默认只对中文查询生效）。
//
// 为什么必须按语言切：同一个 reranker、同一批候选，实测（2026-11-30，TOPN=8）
//
//	中文复述 paraphrase-60：hit@1 14 → **21**（+7）
//	英文集 en-holdout：37 → **26**（−11）、en-80：44 → 44（不动）
//
// 英文查询在中文语料上本来就靠标题/合成问/跨语言向量命中，cross-encoder 拿"英文问句 +
// 中文片段"打分是这一步最弱的用法 —— 名次一被它接管，原先靠通道融合挣来的位置就还回去了。
// 想全语言开：`MNEMO_RERANK_LANG=any`（实测就是上面那组数）。
func rerankLangOK(query string) bool {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("MNEMO_RERANK_LANG"))); v == "any" || v == "all" {
		return true
	}
	return !store.IsEnglishQuery(store.Normalize(query))
}

// rerankWorthIt 查询类闸门：**第一名已经有逐字命中时不要重排**。
//
// 依据（2026-11-30，真库 pro，TOPN=8）：同一个 reranker 开/关的差
//
//	needles-950（精确串，top1 恒带 trgm）：635/640/642 → 623/637/642（@1 −12）
//	xling-69（跨语言，top1 带 trgm、score 0.104）：39 → 38
//	paraphrase-60（复述，top1 多数只有 synth+vector）：14/18/27 → **21/24/27**
//
// 读法：查询的字面片段**真的出现在会话里**时，名次应该由精确匹配说话 ——
// cross-encoder 只会拿"语义上像"的会话把它换掉；而复述题的候选本来就没有逐字线索，
// 那才是 cross-encoder 该上场的地方。trgm 是"子串真出现在正文里"的可信信号
// （needles/xling 的 top1 都有它，paraphrase 的 top1 基本没有）。
func rerankWorthIt(hits []Hit) bool {
	if len(hits) == 0 {
		return false
	}
	// MNEMO_RERANK_GATE：lex（默认）= 首名有任何词法路命中（cjk/fts/trgm）就不重排；
	// trgm = 只有子串命中才跳过（放宽：paraphrase @1 +7，但 xling −1、p95 360ms）。
	// 伪会话（笔记/页/文档）不重排：它们的 lane 是 note/page/doc，不是 cjk/fts/trgm，
	// 会从词法闸漏过去。实测 notes-20 开重排后 p50 24 → 219 ms / p95 33 → 310 ms，
	// 命中数一条没变；代价是 needles-950 @1 637→635（2 题的正确会话原本靠"把笔记降下去"才到第 1）。
	if strings.HasPrefix(hits[0].SessionID, "note:") ||
		strings.HasPrefix(hits[0].SessionID, "page:") ||
		strings.HasPrefix(hits[0].SessionID, "doc:") {
		return false
	}
	lexical := strings.TrimSpace(os.Getenv("MNEMO_RERANK_GATE")) != "trgm"
	for _, l := range hits[0].Lanes {
		if strings.HasPrefix(l, "trgm") {
			return false
		}
		if lexical && (strings.HasPrefix(l, "cjk") || strings.HasPrefix(l, "fts") || strings.HasPrefix(l, "note")) {
			return false
		}
	}
	return true
}

// 送进 cross-encoder 的文本来源（`MNEMO_RERANK_TEXT`）。
//
// 为什么要有这个旋钮（2026-12-01）：paraphrase 剩下的 5 条漏召**全是语义路**（synth+vector）
// 且分差只有 0.004~0.02 —— 名次基本是随机定的。而"标题 + 命中片段"往往不含结论句，
// cross-encoder 无从判断"这段到底有没有回答问题"。会话卡的 digest 就是结论骨架，
// 换成它（或拼在片段前面）是唯一没试过的文本来源。
const (
	rerankTextSnippet     = "snippet"
	rerankTextCard        = "card"
	rerankTextCardSnippet = "card+snippet"
)

func rerankTextMode() string {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("MNEMO_RERANK_TEXT"))); v {
	case rerankTextCard, rerankTextCardSnippet:
		return v
	}
	return rerankTextSnippet
}

// rerankHitTextMode 按 textMode 取重排文本（默认 snippet = 历史行为，逐字节不变）。
func rerankHitTextMode(h Hit, mode string, cards map[string]store.Card) string {
	if mode != rerankTextSnippet {
		card, ok := cards[h.SessionID]
		if ok && strings.TrimSpace(card.Digest) != "" {
			// 与 snippet 路径同一个字节上限：文本来源是变量，长度不是
			// （不截的话延迟从 290 ms 涨到 730 ms，那次实验两个变量一起动了）。
			return clipRerankDoc(strings.TrimSpace(card.Digest))
		}
	}
	return rerankHitText(h)
}

// rerankHit 送去重排的文本：标题 + 代表事件切片（系统已经拿到的东西，不额外查库）。
//
// 为什么不送整段会话：cross-encoder 的输入越长越慢、越噪；标题+命中片段正是
// "这条会话在讲什么"的最小可判据，也是标题通道已经在用的那两段。
func rerankHitText(h Hit) string {
	t := strings.TrimSpace(h.Title)
	body := strings.TrimSpace(h.Event.Text)
	if t != "" && body != "" {
		t += "\n"
	}
	return clipRerankDoc(t + body)
}

// clipRerankDoc 截到 `MNEMO_RERANK_DOC_BYTES`（默认 240 字节）。
//
// 文本长度直接决定延迟（llama.cpp 的 rerank 按文档逐段前向：实测 200 字/段约 45 ms、
// 120 字/段约 28 ms）。交叉验证过：120/180/300/480 四档**都比 240 差**
// （paraphrase @1 23 → 20/21/22/20，§134）—— 240 是这条曲线上的峰，不是随手取的。
func clipRerankDoc(s string) string {
	if max := envInt("MNEMO_RERANK_DOC_BYTES", 240); max > 0 && len(s) > max {
		s = strings.ToValidUTF8(s[:max], "")
	}
	return s
}

// rerankHead 按 cross-encoder 分数重排前 K 名。**只动名次**：分值、候选集、尾部都不变。
//
// 返回 (重排后的 hits, 是否真的动过)。任何失败都返回原值 + false（调用方不需要分支）。
func (r *Recaller) rerankHead(ctx context.Context, query string, hits []Hit) ([]Hit, bool) {
	return r.rerankHeadN(ctx, query, hits, rerankTopN())
}

// rerankHeadN 同 rerankHead，但显式给重排段数（注入路径要从 5 段里挑 3 段，见 injectRerankTopN）。
func (r *Recaller) rerankHeadN(ctx context.Context, query string, hits []Hit, topN int) ([]Hit, bool) {
	if len(hits) < 2 {
		return hits, false
	}
	n := len(hits)
	if topN > 0 && n > topN {
		n = topN
	}
	mode := rerankTextMode()
	var digests map[string]store.Card
	if mode != rerankTextSnippet {
		// 一次 IN 查询取头部 n 条的会话卡（伪会话没有卡，跳过）。
		sids := make([]string, 0, n)
		for i := 0; i < n; i++ {
			if !isPseudoID(hits[i].SessionID) {
				sids = append(sids, hits[i].SessionID)
			}
		}
		if cs, err := r.db.CardsBySessionIDs(sids); err == nil {
			digests = cs
		}
	}
	docs := make([]string, n)
	for i := 0; i < n; i++ {
		docs[i] = rerankHitTextMode(hits[i], mode, digests)
	}
	scores, err := r.postRerank(ctx, query, docs)
	if err != nil || len(scores) != n {
		rerankDegraded.Add(1)
		return hits, false
	}
	// 稳定排序：分数相同就保持原相对次序（同分时主链路的名次仍然说话）。
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return scores[idx[a]] > scores[idx[b]] })
	out := make([]Hit, len(hits))
	for i := 0; i < n; i++ {
		out[i] = hits[idx[i]]
	}
	copy(out[n:], hits[n:])
	return out, true
}

// postRerank 发一次重排请求，返回每段的分数（按传入顺序）。
func (r *Recaller) postRerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	// 外发闸：请求体里是用户原句 + 会话标题 + 命中片段，等于把工作日志送出去。
	// 地址只是环境变量，脚本/CI/dotenv 都可能带错 —— 所以闸在代码里，不在文档里。
	if !RerankRemoteAllowed(rerankURL()) {
		rerankRemoteBlocked.Add(1)
		return nil, errRerankRemoteBlocked
	}
	body, err := json.Marshal(map[string]any{"query": query, "documents": docs})
	if err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, rerankTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, rerankURL(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var out struct {
		Results []struct {
			Index int     `json:"index"`
			Score float64 `json:"relevance_score"`
		} `json:"results"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Results) != len(docs) {
		return nil, errRerankShape
	}
	scores := make([]float64, len(docs))
	for _, x := range out.Results {
		if x.Index < 0 || x.Index >= len(scores) {
			return nil, errRerankShape
		}
		scores[x.Index] = x.Score
	}
	return scores, nil
}
