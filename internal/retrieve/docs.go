package retrieve

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/nekoleamo/mnemo/internal/docs"

	"github.com/nekoleamo/mnemo/internal/store"
)

// 外部文档路。**默认关闭**：`MNEMO_PRIOR_DOC` 默认 0。
//
// 为什么默认关（这条比实现重要）：这类"把整个目录塞进提示"的功能失败不是因为技术，是因为每轮往提示里塞
// 约 7.4K token 而实际调用为零 —— 花钱买了个没人用的入口。所以这一层必须做到
// "没打开就一分钱不花、一个字节不进提示"，包括：
//   - 召回权重默认 0（本文件）；
//   - `inject` 只走 recall 的默认预算，不会因为 doc 层多出内容（docs/docs.go 有测试钉住）；
//   - `doctor` 只报"文档层：未索引/已索引"，不存在于任何默认提示里。

const docPrefix = "doc:"

// DocSessionID 文档段 → 伪会话 ID。
func DocSessionID(id int64) string { return docPrefix + strconv.FormatInt(id, 10) }

// docID 伪会话 ID → 文档段 id（不是文档段返回 0）。
func docID(sid string) int64 {
	if !strings.HasPrefix(sid, docPrefix) {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(sid, docPrefix), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// docMinCosine 进结果的余弦下限（与笔记/页同一道闸）。
const docMinCosine = 0.08

// docHits 文档路的加分。
//
// 打分与笔记一致（余弦 × w），因为它们的形态相同：一段短文本 + 一个查询。
// 但多两个文档独有的信号：
//   - **相对路径命中**：查询里出现路径片段（`store/pages`）时，路径匹配比正文匹配更有意义；
//   - **lang 弱加权**：查询是代码形态（含 `func`/`()`/`;`）时，代码文件的段略微加分。
func (r *Recaller) docHits(ctx context.Context, norm string) map[string]float64 {
	out := map[string]float64{}
	w := envFloat("MNEMO_PRIOR_DOC", 0) // 默认关
	if w == 0 || norm == "" {
		return out
	}
	// 与笔记/页同一道"像人话"的闸门：随机串切出的高频块会撞上任何文档
	if envInt("MNEMO_DOC_GATE", 1) == 1 && !r.synthEligible(norm) {
		return out
	}
	// 路径/标识符类查询不挂文档："这个路径在哪"归 doc find，
	// 挂在会话结果后面只会挤占注意力（实测精确集最贵的沪深就是这类查询）。
	if envInt("MNEMO_DOC_IDENT_GATE", 1) == 1 && hasIdentToken(norm) {
		return out
	}
	qtokens := queryTokens(norm)
	if len(qtokens) == 0 {
		return out
	}
	ids := r.docCandidates(ctx, norm)
	if len(ids) == 0 {
		return out
	}
	chunks, docs, err := r.db.DocChunksByIDs(ids)
	if err != nil {
		return out
	}
	// 路径/命令类查询：文档段容易抢第一，但"这个路径在哪"应该交给代码检索，不是文档层。
	// 与笔记同一条规则（hasIdentToken × 0.35）。
	if envFloat("MNEMO_DOC_IDENT", 0.35) != 1 && hasIdentToken(norm) {
		w *= envFloat("MNEMO_DOC_IDENT", 0.35)
	}
	minCos := envFloat("MNEMO_DOC_MIN", docMinCosine)
	codeQuery := looksLikeCode(norm)
	pathBonus := envFloat("MNEMO_DOC_PATH", 0.25)
	for id, c := range chunks {
		doc, ok := docs[c.DocID]
		if !ok {
			continue
		}
		_, cos := noteScore(qtokens, ftsTokens(store.Bigrams(store.Normalize(c.Text))))
		pathHit := pathMatch(qtokens, doc.Rel)
		if cos < minCos && !pathHit {
			continue
		}
		score := w*cos + w*pathBonus*float64(boolScore(pathHit))
		if codeQuery && isCodeLang(doc.Lang) {
			score *= 1.1
		}
		if score <= 0 {
			continue
		}
		out[DocSessionID(id)] = score
	}
	return out
}

// docCandidates 取候选段（两路 FTS，各 LIMIT 200）。
func (r *Recaller) docCandidates(ctx context.Context, norm string) []int64 {
	lanes := []struct{ sql, arg string }{}
	if a := wordQueryJoin(norm, true); a != "" {
		lanes = append(lanes, struct{ sql, arg string }{`SELECT rowid FROM doc_chunks_fts
			WHERE doc_chunks_fts MATCH ?1 ORDER BY rank LIMIT 200`, a})
	}
	if a := bigramOR(norm); a != "" {
		lanes = append(lanes, struct{ sql, arg string }{`SELECT rowid FROM doc_chunks_fts
			WHERE doc_chunks_fts MATCH ?1 ORDER BY rank LIMIT 200`, a})
	}
	seen := map[int64]struct{}{}
	var ids []int64
	for _, ln := range lanes {
		rows, err := r.db.R().QueryContext(ctx, ln.sql, ln.arg)
		if err != nil {
			continue // v12 之前的老库：当没这一路
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return ids
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		rows.Close()
	}
	if len(ids) > 400 {
		ids = ids[:400]
	}
	return ids
}

// hydrateDocs 把文档段补成 Hit：标题是"相对路径:行号区间"，正文是段内容。
func (r *Recaller) hydrateDocs(ctx context.Context, ids []int64, snippet int) (map[string]Hit, error) {
	out := map[string]Hit{}
	if len(ids) == 0 {
		return out, nil
	}
	chunks, docs, err := r.db.DocChunksByIDs(ids)
	if err != nil {
		return nil, err
	}
	for id, c := range chunks {
		doc, ok := docs[c.DocID]
		if !ok {
			continue
		}
		text := c.Text
		if snippet > 0 && len(text) > snippet {
			text = trimBrokenTail(text[:snippet])
		}
		out[DocSessionID(id)] = Hit{
			SessionID: DocSessionID(id),
			Project:   doc.Lang,
			Title:     c.String(doc),
			StartedAt: doc.MTime,
			Event:     EventHit{Kind: "doc", Text: text},
		}
	}
	return out, nil
}

// pathMatch 查询里的词是否出现在相对路径里（`store/pages` 命中 `internal/store/pages.go`）。
func pathMatch(qtokens []string, rel string) bool {
	if rel == "" {
		return false
	}
	lower := strings.ToLower(rel)
	for _, tok := range qtokens {
		if len([]rune(tok)) < 3 {
			continue
		}
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

// looksLikeCode 查询是代码形态（`func`/`()`/`;`/`{}`），代码文件的段更可能是答案。
func looksLikeCode(norm string) bool {
	for _, m := range []string{"func ", "()", "{}", "=>", "def ", "class ", ";;"} {
		if strings.Contains(norm, m) {
			return true
		}
	}
	return false
}

// isCodeLang 扩展名是不是代码。
func isCodeLang(lang string) bool {
	switch lang {
	case "go", "py", "ts", "tsx", "js", "jsx", "rs", "java", "c", "h", "cc", "cpp", "sh", "ps1", "sql":
		return true
	}
	return false
}

func boolScore(b bool) int {
	if b {
		return 1
	}
	return 0
}

// docTailOn 尾部参考是否启用。
//
// **默认开**（2026-11-24 调整）：条件是"库里有文档索引"——没索引过的人完全零影响，
// 索引过的人则自动获得"另见文档"，不需要记住任何环境变量。
// 关掉：`MNEMO_DOC_TAIL=0`。
//
// 为什么现在敢默认开：tail 模式实测零代价 —— 全量评测集指标一字不差，p50 +0~1 ms
// （p95 持平）。之前 +7 ms 的根因是 tail 模式下仍在算 mix 用的 docHits（白查 400 段），
// 已修掉。注入档不算尾部（会丢弃它），所以每轮路径零成本。
// DocTailOn / DocModeName 是给界面看的只读访问器（调试台要显示"尾部开着还是关着"）。
// 为什么不在界面里再拼一遍环境变量判断：口径只能有一处，分叉了就会出现
// "页面写着开、实际没挂尾部"这种查不出来的 bug。
func (r *Recaller) DocTailOn() bool { return r.docTailOn() }

// DocModeName 文档命中怎么参与召回：tail（默认）/ mix。
func DocModeName() string { return docMode() }

func (r *Recaller) docTailOn() bool {
	if v := strings.TrimSpace(os.Getenv("MNEMO_DOC_TAIL")); v != "" {
		return v != "0" && !strings.EqualFold(v, "off") && !strings.EqualFold(v, "false")
	}
	// 没显式设置：有文档才开
	return r.hasDocs()
}

// hasDocs 库里有没有文档索引（懒加载一次，CLI 每条命令一次SELECT 也算便宜）。
func (r *Recaller) hasDocs() bool {
	r.docsOnce.Do(func() {
		var one int
		if err := r.db.R().QueryRow(`SELECT 1 FROM docs LIMIT 1`).Scan(&one); err == nil {
			r.docsCache = true
		}
	})
	return r.docsCache
}

// docMode 文档命中怎么参与召回：
//
//	"tail"（默认）挂在本轮真实命中之后，**不占排名名额** —— 结构上不可能影响会话指标；
//	"mix"        与笔记/页/会话同台竞争（实测负收益：精确集 hit@1 858→823、notes-20 10→7、
//	             p95 45→93 ms；且路径类查询的 doc 段能拿 0.13 分压过会话），只留作对照实验（默认关）。
//
// 为什么默认 tail：文档与会话是**两个证据体系**，"这件事当时怎么定的"（会话）
// 与"哪份文档写过这句"（文档）不该共用一个排名。混排的失败不是权重没调好，是范畴错误。
func docMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MNEMO_DOC_MODE"))) {
	case "mix":
		return "mix"
	case "tail", "":
		return "tail"
	}
	return "tail"
}

// looksLikeQuestion 查询是不是"提问式"（含疑问标记或以问号结尾）。
//
// 为什么用它当闸门：doc 尾部是"另见参考资料"，只有在用户真的在**问哪里写过**时才有价值。
// 实测这条闸门把自然语言陈述句的额外延迟（+8~18 ms）直接砍掉，而文档类问题的可见率不变。
func looksLikeQuestion(q string) bool {
	q = strings.TrimSpace(q)
	if q == "" {
		return false
	}
	if strings.HasSuffix(q, "?") || strings.HasSuffix(q, "？") {
		return true
	}
	for _, m := range []string{"为什么", "怎么", "如何", "哪里", "哪儿", "哪个", "哪些", "什么", "多少",
		"是否", "要不要", "能不能", "在哪", "何时", "谁"} {
		if strings.Contains(q, m) {
			return true
		}
	}
	return false
}

// hydrateDocTail 取前 N 条**文档检索结果**挂在本轮命中之后。
//
// 为什么用 docs.Find 而不是按 docHits 的余弦分数挑：余弦只算"词覆盖率"，
// 而"这句话在哪份文档里"最有效的信号是**短语命中**（docs.Find 里 +0.6 的那条）。
// 实测按余弦挑 top-2 时正确答案只出现 4/10；改用 docs.Find 的打分后是 9/10。
//
// 默认 3 条：见下方 n 的注释（2/3/5/8 的命中对照）。
func (r *Recaller) hydrateDocTail(ctx context.Context, query string, opt Options) []Hit {
	// 只对"提问式"查询挂尾部：尾部是"另见参考资料"，服务的是"哪份文档写过这个"。
	// 陈述式查询（"每天额度用满之后就打不动了"）挂参考文档只是噪声，还白花几毫秒。
	if !looksLikeQuestion(query) {
		return nil
	}
	// 默认 3 条：实测"文档类问题能否看到正确文档"随 N 上升（2→5/10、3→7/10、5→8/10、8→9/10），
	// 但尾部条目本身是噪声（会稀释注意力）。3 条是这个折中的落点。
	n := envInt("MNEMO_DOC_TAIL_N", 3)
	if n <= 0 {
		return nil
	}
	found, err := docs.Find(r.db, query, n)
	if err != nil || len(found) == 0 {
		return nil
	}
	out := make([]Hit, 0, len(found))
	for _, d := range found {
		text := d.Text
		if opt.Snippet > 0 && len(text) > opt.Snippet {
			text = trimBrokenTail(text[:opt.Snippet])
		}
		out = append(out, Hit{
			SessionID: DocSessionID(d.DocID),
			Title:     fmt.Sprintf("%s:%d-%d", d.Rel, d.LineFrom, d.LineTo),
			StartedAt: 0,
			Score:     d.Score,
			Lanes:     []string{"doc"},
			Event:     EventHit{Kind: "doc", Text: text},
			Tail:      true,
		})
	}
	return out
}
