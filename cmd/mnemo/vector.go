package main

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/nekoleamo/mnemo/internal/digest"
	"github.com/nekoleamo/mnemo/internal/docs"
	"github.com/nekoleamo/mnemo/internal/retrieve"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// pro 档向量层：离线把会话画像喂给本机 embedding 服务，落成 session_vectors 表。
//
// 与 LSA / 模板问一样是**派生层**（可随时重建、可整表丢弃），区别只有一点：
// 它需要一台 embedding 服务（默认 127.0.0.1:18201）。所以它只在显式 `vector build`
// 之后才有数据，运行时要 `MNEMO_VECTOR=1` 才参与召回，且只对 fix/orient 这两个
// 非主链路 mode 生效（主链路 recall 的 6ms 预算不动）。
func vectorCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "vector",
		Short: "pro 档向量层：会话向量（离线用本机 embedding 服务生成）",
	}
	c.AddCommand(vectorBuildCmd(), vectorStatsCmd())
	return c
}

func vectorBuildCmd() *cobra.Command {
	var (
		dbPath  string
		url     string
		model   string
		batch   int
		conc    int
		timeout time.Duration
		limit   int
		kind    string
		force   bool
		rebuild bool
	)
	c := &cobra.Command{
		Use:   "build",
		Short: "重建向量（会话：整表替换；doc：按文件增量）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			// 档位闸门：建向量必须调 embedding 服务，属于 pro 能力（见 internal/tier）。
			// base 档拒绝，而不是"顺手帮你调一下" —— base 的承诺是不调模型，
			// 一次误调就会让"零模型"这句话不再可信。
			if err := requireTierFor(db, "vector-build"); err != nil {
				return err
			}
			// --rebuild 是全量重建：不能同时给 --limit（以前静默把 limit 置 0，
			// 用户以为只重建前 N 个，实际整张表被清空重建）。
			if rebuild && cmd.Flags().Changed("limit") {
				return fmt.Errorf("--rebuild 是全量重建，不能与 --limit 同用（要全量去掉 --limit，要部分别加 --rebuild）")
			}
			// --limit 负数会让下游 `limit > 0` 的判断失效，静默变成"全部"
			// （2026-12-31 审查 · class=flag-silent-override）。
			if limit < 0 {
				return fmt.Errorf("--limit 不能为负数（0=全部）：得到 %d", limit)
			}
			// --concurrency 只作用于 session 层（doc 层 docs.BuildVectors 只有 Batch/Limit）：
			// 显式给了就必须说清，不能静默无效（2026-12-30 审查 · class=flag-silent-override）。
			if kind == "doc" && cmd.Flags().Changed("concurrency") {
				return fmt.Errorf("--concurrency 只作用于 session 层；--kind doc 按文件串行建向量，去掉 --concurrency 再跑")
			}
			switch kind {
			case "doc":
				return buildDocVectors(cmd, db, url, model, batch, limit, timeout, force, rebuild)
			case "", "session":
				// --rebuild = 全量重建：清空整表
				if rebuild {
					limit = 0
				}
			default:
				return fmt.Errorf("--kind 只接受 session（默认）或 doc，得到 %q", kind)
			}

			rows, err := db.R().Query(`SELECT id, COALESCE(title,''), COALESCE(project,'') FROM sessions
				WHERE deleted_at IS NULL ORDER BY started_at, id`)
			if err != nil {
				return err
			}
			type sess struct{ id, title, project string }
			var ids []sess
			for rows.Next() {
				var s sess
				if err := rows.Scan(&s.id, &s.title, &s.project); err != nil {
					rows.Close()
					return err
				}
				ids = append(ids, s)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if limit > 0 && len(ids) > limit {
				ids = ids[:limit]
			}
			if len(ids) == 0 {
				return fmt.Errorf("库里没有会话，先跑 mnemo index")
			}

			// flag > 环境变量 > 库里的配置 > 内置默认（与召回侧同一套解析，见 retrieve.ResolveEmbed）
			cfg := retrieve.ResolveEmbed(db)
			if url == "" {
				url = cfg.URL
			}
			if model == "" {
				model = cfg.Model
			}
			if url == "" || model == "" {
				return fmt.Errorf("还没配 embedding 目标（没有内置默认值）：\n" +
					"  mnemo model set embed_url http://127.0.0.1:18201   # 本地 llama.cpp / TEI / 任意 OpenAI 兼容\n" +
					"  mnemo model set embed_model <模型名>                # 必须与服务实际加载的一致\n" +
					"也可以 --url/--model 临时指定")
			}
			client := vector.New(url, model, timeout).WithKey(cfg.Key)
			if batch <= 0 {
				batch = 16
			}
			res, err := buildSessionVectors(cmd.Context(), db, client, batch, conc, limit, nil, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "已写入 %d 个会话 / %d 段向量（%s，维度 %d），跳过空画像 %d 个，用时 %s\n",
				res.Kept, res.Segs, client.Model(), res.Dim, res.Skipped, res.Elapsed.Round(time.Second))
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&url, "url", "", "embedding 服务地址（OpenAI 兼容；默认取库里的配置 / 环境变量 / 本机 18201）")
	c.Flags().StringVar(&model, "model", "", "模型名（同上）")
	c.Flags().IntVar(&batch, "batch", 16, "每批多少条")
	c.Flags().IntVar(&conc, "concurrency", 0, "并发请求数（仅 session 层；0=自动：本机 1、线上 4。见 docs/embedding-选型.md）")
	c.Flags().DurationVar(&timeout, "timeout", 120*time.Second, "单批请求超时")
	c.Flags().IntVar(&limit, "limit", 0, "最多处理多少个会话 / 文件（0=全部，负数报错）")
	c.Flags().StringVar(&kind, "kind", "session", "哪一层：session（会话画像，默认）| doc（文档段）")
	c.Flags().BoolVar(&force, "force", false, "忽略水位全部重算（改了切段/归一化规则必须用它）")
	c.Flags().BoolVar(&rebuild, "rebuild", false, "先清空该层向量再建")
	return c
}

// buildDocVectors `vector build --kind doc`：文档段向量（A2）。
//
// 与会话向量差别很大，所以单独一段：会话是"整表替换 + 按会话画像分段"，doc 是
// "按文件增量 + 判据是 docs.mtime/bytes"。混在一个函数里只会让改一边的人踩到另一边。
// 档位用的是新登记的能力 `doc-vector`（pro）：只建文档向量、不建会话向量是真实场景，
// 借用 `vector-build` 会让"我只开了文档向量"看起来像配错了。
func buildDocVectors(cmd *cobra.Command, db *store.DB, url, model string, batch, limit int,
	timeout time.Duration, force, rebuild bool) error {
	if err := requireTierFor(db, "doc-vector"); err != nil {
		return err
	}
	cfg := vector.ResolveConfig(db)
	if url == "" {
		url = cfg.URL
	}
	if model == "" {
		model = cfg.Model
	}
	if url == "" || model == "" {
		return fmt.Errorf("还没配 embedding 目标（没有内置默认值）：\n" +
			"  mnemo model set embed_url http://127.0.0.1:18201   # 本地 llama.cpp / TEI / 任意 OpenAI 兼容\n" +
			"  mnemo model set embed_model <模型名>                # 必须与服务实际加载的一致")
	}
	client := vector.New(url, model, timeout).WithKey(cfg.Key)
	res, err := docs.BuildVectors(cmd.Context(), db, client, docs.BuildOpt{
		Batch: batch, Limit: limit, Force: force, Rebuild: rebuild, Out: cmd.OutOrStdout(),
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(),
		"已写入 %d 段 / %d 个文件（%s，维度 %d），水位命中跳过 %d 个文件，用时 %s\n",
		res.Chunks, res.Docs, model, res.Dim, res.Skipped, res.Elapsed.Round(time.Second))
	if res.Chunks > 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "用法：pro 档下 doc find 自动带上向量路（MNEMO_DOC_VECTOR=0 可关）")
	}
	return nil
}

// vectorRun 一次建向量的结果。
type vectorRun struct {
	Kept    int // 覆盖的会话数
	Segs    int // 写入的向量行数（会话 × 段）
	Dim     int
	Skipped int
	Elapsed time.Duration
}

// segment 一段画像文本。
type segment struct {
	name string
	text string
}

// segmentTexts 一个会话的画像分段：标题/项目、首条提问、末条回答。
// 只取这三段是有意的：更多段会让行数与建向量时间线性上涨，而这三段覆盖了
// "用户当时怎么问""最后结论是什么""项目与标题"三种最像的语义。
func segmentTexts(db *store.DB, sid, title, project string) []segment {
	head := strings.TrimSpace(title)
	if p := projectName(project); p != "" && p != "-" {
		head = strings.TrimSpace(head + " " + p)
	}
	out := []segment{{name: "title", text: head}}
	var ask, answer string
	_ = db.R().QueryRow(`SELECT CAST(substr(CAST(text AS BLOB),1,400) AS TEXT) FROM events
		WHERE session_id = ?1 AND kind = 'turn' AND role = 'user' ORDER BY turn_idx LIMIT 1`, sid).Scan(&ask)
	_ = db.R().QueryRow(`SELECT CAST(substr(CAST(text AS BLOB),1,500) AS TEXT) FROM events
		WHERE session_id = ?1 AND kind = 'turn' AND role = 'assistant' ORDER BY turn_idx DESC LIMIT 1`, sid).Scan(&answer)
	out = append(out, segment{name: "ask", text: strings.Join(strings.Fields(ask), " ")})
	out = append(out, segment{name: "answer", text: strings.Join(strings.Fields(answer), " ")})
	// digest：把整段会话的「主题词」再压一段（标题 + 前若干条事件，按字节封顶）。
	// 为什么需要它：人工复述类查询问的是"那次到底聊了什么"（如「上下文库被我删掉的原因」），
	// 而 title/ask/answer 三段只覆盖了开头与结尾 —— 实测这类查询的期望会话连"无阈值"的
	// 向量 top-800 里都有一半进不来。digest 与伪文档同源，成本 = 每会话多一行向量。
	if n := envIntOr("MNEMO_VECTOR_DIGEST_BYTES", 1500); n > 0 {
		// MODE：0 = 前缀原文（老行为）/ 1 = 提纲 / 2 = 提纲+前缀（**默认**）/ 3 = 提纲+抽取式伪页 / 4 = 三种都要
		switch mode := envIntOr("MNEMO_VECTOR_DIGEST_MODE", 2); mode {
		case 1:
			if t := digest.Outline(db, sid, head, n); t != "" {
				out = append(out, segment{name: "digest0", text: t})
			}
		case 2:
			if t := digest.Outline(db, sid, head, n); t != "" {
				out = append(out, segment{name: "outline", text: t})
			}
			chunk := envIntOr("MNEMO_VECTOR_DIGEST_CHUNK", n)
			out = append(out, digestSegments(db, sid, head, n, chunk)...)
		case 3:
			// 提纲 + 抽取式伪页（不带原文前缀：两种结构化的表示已经覆盖两端）
			if t := digest.Outline(db, sid, head, n); t != "" {
				out = append(out, segment{name: "outline", text: t})
			}
			if t := extractiveDigest(db, head, sid, n, envIntOr("MNEMO_VECTOR_PAGE_SENTS", 6)); t != "" {
				out = append(out, segment{name: "page", text: t})
			}
		case 4:
			// 三种都要（最贵）
			if t := digest.Outline(db, sid, head, n); t != "" {
				out = append(out, segment{name: "outline", text: t})
			}
			if t := extractiveDigest(db, head, sid, n, envIntOr("MNEMO_VECTOR_PAGE_SENTS", 6)); t != "" {
				out = append(out, segment{name: "page", text: t})
			}
			chunk := envIntOr("MNEMO_VECTOR_DIGEST_CHUNK", n)
			out = append(out, digestSegments(db, sid, head, n, chunk)...)
		default:
			chunk := envIntOr("MNEMO_VECTOR_DIGEST_CHUNK", n)
			out = append(out, digestSegments(db, sid, head, n, chunk)...)
		}
	}
	return out
}

// extractiveDigest 会话的抽取式摘要（"伪页"）：在会话内部按 tf-idf 选最信息密集的句子。
//
// 为什么需要它：outlineDigest 只给"骨架"（问过什么 / 结论 / 文件 / 命令），
// 中段那些"为什么这么定、踩了什么坑"的句子它一条都不带。而人工集里降不动的复述查询
// （"当初为什么把那个上下文检索服务下线了"）答案恰恰是这些中段句子。
//
// 零模型：句内 token（CJK bigram + ASCII 整词）按**会话内** df 算 idf，句子得分 = Σidf / sqrt(句长)。
// 不用全局语料的 idf：一个会话里"什么才是重点"是相对它自己而言的（经典 TextRank 的做法）。
// 选句后按原顺序拼回去，并跳过与已选句子高度重叠的（避免六句都在说同一件事）。
func extractiveDigest(db *store.DB, head string, sid string, maxBytes, maxSent int) string {
	rows, err := db.R().Query(`SELECT CAST(substr(CAST(text AS BLOB),1,400) AS TEXT) FROM events
		WHERE session_id = ?1 AND length(text) > 40 ORDER BY turn_idx LIMIT 600`, sid)
	if err != nil {
		return ""
	}
	type sent struct {
		text string
		toks map[string]struct{}
	}
	var sents []sent
	df := map[string]int{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			break
		}
		for _, part := range splitSentences(raw) {
			if len(part) < 12 {
				continue // 太短的句子（"好的""继续"）信息量太低
			}
			toks := map[string]struct{}{}
			for _, t := range strings.Fields(store.Bigrams(store.Normalize(part))) {
				if len([]rune(t)) >= 2 {
					toks[t] = struct{}{}
				}
			}
			if len(toks) < 3 {
				continue
			}
			for t := range toks {
				df[t]++
			}
			sents = append(sents, sent{text: part, toks: toks})
		}
	}
	rows.Close()
	if len(sents) < 3 {
		return ""
	}
	n := float64(len(sents))
	score := make([]float64, len(sents))
	for i, s := range sents {
		var sum float64
		for t := range s.toks {
			sum += math.Log(1 + n/float64(df[t]))
		}
		score[i] = sum / math.Sqrt(float64(len(s.toks)))
	}
	// 按分数取前 maxSent 条，再按原文顺序输出
	order := make([]int, len(sents))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return score[order[a]] > score[order[b]] })
	var picked []int
	used := map[string]struct{}{}
	for _, idx := range order {
		if len(picked) >= maxSent {
			break
		}
		dup := false
		for _, p := range picked {
			if tokenOverlap(sents[idx].toks, sents[p].toks) > 0.6 {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		_ = used
		picked = append(picked, idx)
	}
	sort.Ints(picked)
	var b strings.Builder
	b.WriteString(head)
	for _, idx := range picked {
		piece := " ¶ " + sents[idx].text
		if b.Len()+len(piece) > maxBytes {
			break
		}
		b.WriteString(piece)
	}
	return strings.TrimSpace(b.String())
}

// splitSentences 中文/英文断句（按句末标点与换行切）。
func splitSentences(s string) []string {
	var out []string
	var cur strings.Builder
	for _, r := range s {
		cur.WriteRune(r)
		switch r {
		case '。', '！', '？', '!', '?', '\n':
			out = append(out, strings.Join(strings.Fields(cur.String()), " "))
			cur.Reset()
		}
	}
	if t := strings.Join(strings.Fields(cur.String()), " "); t != "" {
		out = append(out, t)
	}
	return out
}

// tokenOverlap 两个 token 集合的 Jaccard 相似度（去重用）。
func tokenOverlap(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for t := range a {
		if _, ok := b[t]; ok {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

// textCol 跑一条查询，收第一列文本（提纲抽取用；出错就当没有）。

// digestSegments 把会话内容切成若干段，每段单独一行向量（顶多 maxBytes 总量）。
// 为什么要分段而不是取一段开头：主题常常出现在二十几轮之后，只取开头等于永远看不到它。
// 分段后召回侧取「最像的那一段」（max-pool），与现有 title/ask/answer 的多段表示同一个机制。
func digestSegments(db *store.DB, sid, head string, maxBytes, chunk int) []segment {
	if chunk <= 0 {
		chunk = maxBytes
	}
	var out []segment
	buf := head
	flush := func() {
		if strings.TrimSpace(buf) != "" {
			out = append(out, segment{name: fmt.Sprintf("digest%d", len(out)), text: strings.TrimSpace(buf)})
		}
		buf = ""
	}
	rows, err := db.R().Query(`SELECT CAST(substr(CAST(text AS BLOB),1,600) AS TEXT) FROM events
		WHERE session_id = ?1 ORDER BY turn_idx LIMIT 400`, sid)
	if err != nil {
		return nil
	}
	var texts []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			break
		}
		t = strings.Join(strings.Fields(t), " ")
		if t != "" {
			texts = append(texts, t)
		}
	}
	rows.Close()
	// MNEMO_VECTOR_DIGEST_SPREAD=1：在整段会话里**均匀抽样**而不是只取开头。
	// 长会话里"那件事"常常发生在二十几轮之后，只取前缀的结构性看不到它。
	if envIntOr("MNEMO_VECTOR_DIGEST_SPREAD", 0) == 1 && len(texts) > 0 {
		var picked []string
		total := len(head)
		for i := 0; i < len(texts); i++ {
			idx := i * len(texts) / maxInt(1, (maxBytes-len(head))/200) // 按预算粗估条数
			if idx >= len(texts) {
				break
			}
			t := texts[idx]
			if total+len(t) > maxBytes {
				break
			}
			picked = append(picked, t)
			total += len(t)
			if idx+1 < len(texts) {
				i = idx // 跳到下一个抽样点
			}
		}
		texts = picked
	}
	total := len(head)
	for _, t := range texts {
		if total+len(t) > maxBytes {
			break
		}
		if len(buf)+len(t) > chunk {
			flush()
		}
		buf += " / " + t
		total += len(t)
	}
	flush()
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// buildSessionVectors 建向量的实际逻辑（命令与 index 的自动刷新共用）。
//
// onlyIDs 非空时只处理这些会话（增量刷新用）；为空时按 limit 取前 N 个。
// defaultConcurrency 按端点决定默认并发。
//
// 实测（本机 Qwen3-Embedding-0.6B，80 个会话）：
//   - `-np 1` + 并发 1 = 34 s；`-np 1` + 并发 4 = 37 s（请求排队，白排）
//   - 把服务改成 `-np 4` 后并发 1 = **6.7 s**，并发 4 = **20.7 s**（反而慢 3 倍！）
//
// 第二个结果的根因在服务端启动参数：`-np 4` 会把总 context 切成每槽一份
// （日志里 `n_ctx_slot = 512`，-np 1 时是 2048），而一次批量请求有 3000+ token，
// 于是 llama-server 把每个请求拆成很多小块串行处理 —— 并发没省时间，反而多做了解码。
//
// 所以：**本机默认单并发**（要并行就得同时把 `-c` 提高，别只加 -np）；
// 线上 embedding 的耗时大头是网络往返（400~800 ms/次），并发才有意义。
func defaultConcurrency(base string) int {
	u, err := url.Parse(base)
	if err != nil {
		return 1
	}
	host := u.Hostname()
	if host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "" {
		return 1
	}
	return 4
}

func buildSessionVectors(ctx context.Context, db *store.DB, client *vector.Client, batch, conc, limit int, onlyIDs []string, out io.Writer) (vectorRun, error) {
	var res vectorRun
	rows, err := db.R().Query(`SELECT id, COALESCE(title,''), COALESCE(project,'') FROM sessions
		WHERE deleted_at IS NULL ORDER BY started_at, id`)
	if err != nil {
		return res, err
	}
	type sess struct{ id, title, project string }
	var ids []sess
	for rows.Next() {
		var s sess
		if err := rows.Scan(&s.id, &s.title, &s.project); err != nil {
			rows.Close()
			return res, err
		}
		ids = append(ids, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	if len(onlyIDs) > 0 {
		want := make(map[string]struct{}, len(onlyIDs))
		for _, id := range onlyIDs {
			want[id] = struct{}{}
		}
		kept := ids[:0]
		for _, s := range ids {
			if _, ok := want[s.id]; ok {
				kept = append(kept, s)
			}
		}
		ids = kept
	}
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	if len(ids) == 0 {
		return res, fmt.Errorf("库里没有会话，先跑 mnemo index")
	}
	if batch <= 0 {
		batch = 16
	}

	start := time.Now()

	// 分批 + 并发。**为什么需要并发**：实测本机 0.6B 每条 34 ms 与批量大小无关
	// （1/8/16/32/64 条一请求都是 34 ms/条），说明瓶颈是单槽 llama-server 的纯计算，
	// 加大 batch 没有收益。真正的杠杆是"同时发几个请求"：
	//   - 本机 llama-server 起 `-np 1` 时请求会排队，并发不会更快（但也不会更慢）；
	//   - 起 `-np 4` 时并发 4 能把 3.5 分钟压到 1 分钟左右；
	//   - **线上 embedding（升级项）收益最大**：单次 400~800 ms 里绝大部分是网络往返，
	//     并发 4 基本能线性加速。
	type segReq struct {
		sid string
		seg string
		txt string
	}
	type chunk struct {
		reqs []segReq
	}
	var chunks []chunk
	for i := 0; i < len(ids); i += batch {
		j := i + batch
		if j > len(ids) {
			j = len(ids)
		}
		// 画像按段切：标题/项目、首条提问、末条回答。分段的意义是"最像的那一段代表会话"，
		// 单条混合画像会把长会话平均掉（实测纯向量 hit@1 29/60 vs hit@8 47/60）。
		var reqs []segReq
		for k := i; k < j; k++ {
			for _, sg := range segmentTexts(db, ids[k].id, ids[k].title, ids[k].project) {
				if strings.TrimSpace(sg.text) == "" {
					continue
				}
				reqs = append(reqs, segReq{sid: ids[k].id, seg: sg.name, txt: sg.text})
			}
		}
		if len(reqs) == 0 {
			continue
		}
		chunks = append(chunks, chunk{reqs: reqs})
	}
	if conc <= 0 {
		conc = defaultConcurrency(client.Base())
	}
	if conc > len(chunks) && len(chunks) > 0 {
		conc = len(chunks)
	}
	var mu sync.Mutex
	var vecRows []store.VectorRow
	var firstErr error
	var done int
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for ci, ch := range chunks {
		wg.Add(1)
		sem <- struct{}{}
		go func(ci int, ch chunk) {
			defer wg.Done()
			defer func() { <-sem }()
			mu.Lock()
			stop := firstErr != nil
			mu.Unlock()
			if stop {
				return
			}
			texts := make([]string, len(ch.reqs))
			for n, r := range ch.reqs {
				texts[n] = r.txt
			}
			vecs, err := client.Embed(ctx, texts)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("向量化失败（第 %d 批）: %w", ci+1, err)
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			for n, v := range vecs {
				vecRows = append(vecRows, store.VectorRow{SessionID: ch.reqs[n].sid, Seg: ch.reqs[n].seg, Vec: v})
				res.Dim = len(v)
			}
			done++
			if out != nil && (done%5 == 0 || done == len(chunks)) {
				fmt.Fprintf(out, "  已处理 %d/%d 批（%s，并发 %d）\n", done, len(chunks), time.Since(start).Round(time.Second), conc)
			}
			mu.Unlock()
		}(ci, ch)
	}
	wg.Wait()
	if firstErr != nil {
		return res, firstErr
	}
	kept := map[string]struct{}{}
	for _, r := range vecRows {
		kept[r.SessionID] = struct{}{}
	}
	if len(vecRows) == 0 {
		return res, fmt.Errorf("没有可向量化的会话（画像都为空）")
	}
	// limit>0 / onlyIDs 非空 是"只补这几个会话"，不能整表替换（否则把其余会话的向量清掉）
	if err := db.SaveVectorsPartial(client.Model(), vecRows, limit > 0 || len(onlyIDs) > 0); err != nil {
		return res, err
	}
	res.Kept = len(kept)
	res.Segs = len(vecRows)
	res.Elapsed = time.Since(start)
	return res, nil
}

func vectorStatsCmd() *cobra.Command {
	var dbPath, kind string
	c := &cobra.Command{
		Use:   "stats",
		Short: "看向量层规模、覆盖与新鲜度",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			out := cmd.OutOrStdout()
			if kind == "doc" {
				return docVectorStats(cmd, db)
			}
			if kind != "" && kind != "session" {
				return fmt.Errorf("--kind 只接受 session（默认）或 doc，得到 %q", kind)
			}
			n, dim, model, err := db.VectorCounts()
			if err != nil {
				return err
			}
			if n == 0 {
				fmt.Fprintln(out, "库里没有会话向量（跑 mnemo vector build，需要 embedding 服务）")
				return nil
			}
			with, total, err := db.VectorCoverage()
			if err != nil {
				return err
			}

			builtAt, err := db.VectorBuiltAt()
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "会话向量 %d 段 · 维度 %d · 模型 %s\n", n, dim, model)
			// 编码形态与常驻向量体（内存里每一步 1 字节 int8 + 4B 模长，落盘多 4B scale 头）
			if n8, nf32, other, ferr := db.VectorForms(); ferr == nil {
				mem := float64(n*(dim+4)) / (1 << 20)
				memF32 := float64(n*dim*4) / (1 << 20)
				fmt.Fprintf(out, "编码：int8 %d 段 · 旧 f32 %d 段 · 常驻向量体 ≈ %.1f MB（全 f32 时 ≈ %.1f MB）\n",
					n8, nf32, mem, memF32)
				if nf32 > 0 {
					fmt.Fprintf(out, "  旧 f32 行进内存也折成 int8（读不变），但落盘还是 4 倍字节 → mnemo vector build --rebuild 一次转掉\n")
				}
				if other > 0 {
					fmt.Fprintf(out, "  ⚠ %d 段向量字节长度既不是 dim+4 也不是 4*dim（坏行）→ mnemo vector build --rebuild\n", other)
				}
			}
			fmt.Fprintf(out, "覆盖 %d/%d 个会话（缺 %d 个是建向量之后新增的，重跑 vector build 补齐）\n",
				with, total, total-with)
			if builtAt > 0 {
				age := time.Since(time.UnixMilli(builtAt))
				fmt.Fprintf(out, "构建于 %s（%s 前）\n", time.UnixMilli(builtAt).Format("2006-01-02 15:04"), age.Round(time.Minute))
			}
			fmt.Fprintln(out, "用法：MNEMO_VECTOR=1 且 mode=fix/orient 时才参与召回（主链路 recall 不受影响）")
			return nil
		},
	}
	c.Flags().StringVar(&dbPath, "db", defaultDB(), "数据库路径")
	c.Flags().StringVar(&kind, "kind", "session", "哪一层的向量：session（会话，默认）| doc（文档段）")
	return c
}

// docVectorStats `vector stats --kind doc`：覆盖 % / 模型 / 陈旧文件数。
//
// "陈旧"= 文件的 mtime/size 与建向量时记的水位不一致（改了没重建）。这一列比覆盖率更
// 重要：覆盖率 100% 但全是旧规则算的向量，跨语言查不到时会让人以为"向量没用"，
// 而不是"向量过期了"。
func docVectorStats(cmd *cobra.Command, db *store.DB) error {
	out := cmd.OutOrStdout()
	models, err := db.DocVectorModels()
	if err != nil {
		return err
	}
	if len(models) == 0 {
		fmt.Fprintln(out, "库里没有文档段向量（跑 mnemo vector build --kind doc，需要 pro 档与 embedding 服务）")
		return nil
	}
	docsList, err := db.ListDocs("", 1_000_000)
	if err != nil {
		return err
	}
	for _, m := range models {
		with, total, err := db.DocVectorCoverage(m.Model)
		if err != nil {
			return err
		}
		pct := 0.0
		if total > 0 {
			pct = 100 * float64(with) / float64(total)
		}
		fmt.Fprintf(out, "文档段向量 %d 段 · 维度 %d · 模型 %s\n", m.Chunks, m.Dim, m.Model)
		fmt.Fprintf(out, "覆盖 %d/%d 段（%.0f%%）\n", with, total, pct)
		st := db.DocVectorState(m.Model)
		if st.BuiltAt > 0 {
			age := time.Since(time.UnixMilli(st.BuiltAt))
			fmt.Fprintf(out, "构建于 %s（%s 前）\n",
				time.UnixMilli(st.BuiltAt).Format("2006-01-02 15:04"), age.Round(time.Minute))
		}
		stale := 0
		for _, d := range docsList {
			if st.Files[fmt.Sprint(d.ID)] != fmt.Sprintf("%d:%d", d.MTime, d.Bytes) {
				stale++
			}
		}
		fmt.Fprintf(out, "陈旧 %d/%d 个文件（改了没重建；mnemo vector build --kind doc 增量补齐）\n", stale, len(docsList))
	}
	if len(models) > 1 {
		fmt.Fprintln(out, "⚠️ 库里有多个模型的向量：换过模型必须 doc vector clear 后重建（不同模型的向量空间不可比）")
	}
	fmt.Fprintln(out, "用法：pro 档下 doc find 自动融合（MNEMO_DOC_VECTOR_W 调权重，0=关）")
	return nil
}

// envIntOr 读整数环境变量（index 的派生层刷新与 vector build 共用）。
func envIntOr(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
