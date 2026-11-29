package docs

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/nekoleamo/mnemo/internal/rank"
	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// 两路加权 RRF（A2）：FTS 路与 doc 段向量路各出一份排名，按倒数排名融合。
//
// 为什么是 RRF 而不是"把余弦加到 bm25 上"：两边的分数量纲没有可比性（bm25 是负数、
// 随语料规模漂移；余弦在 [0,1]），相加只会让某一路静默主导。RRF 只看**名次**，
// 两路的贡献可以直接用权重表达，`w=0` 还能干净地退回纯 FTS。
//
// 为什么向量路默认权重 1.0（先验）而不是更大：A1 之后 FTS 路在 doc-30 上已经 15/30，
// 向量只补它答不了的那 8 条跨语言；权重越大越容易把"词都对但没回答问题"的段顶上来。
// 实测扫描见 bench-tuning §110（0.6 / 0.8 / 1.0 / 1.4）。
//
// 取值依据（§110 扫描）：60 会把这 20 条候选的名次差异压到 30% 以内，融合几乎不起作用
// （hit@3 15→16）；k=10 时 FTS 首条与第 10 名差 1.8 倍，两路的名次才有意义（15→20）。
const docRRFK = 10.0

// VecOpt 查询侧的向量融合参数。零值 = 关（等价于改造前的纯 FTS）。
type VecOpt struct {
	// Weight 向量路相对 FTS 路的权重（0 = 关；base 档永远是 0）。
	Weight float64
	// Timeout 查询 embedding 的超时（0 → 300 ms；线上服务建议 3000）。
	Timeout time.Duration
	// Client 注入客户端（用例里的桩）；nil 时按库里配置现造。
	Client *vector.Client
	// OutPerFile 输出里每份文件最多几条（0 = 不限）。
	//
	// 为什么需要它：doc_chunks 是**段**粒度，同一份文件的十几个相邻段在融合后
	// 会连续占满前几名 —— 把真正不同的文件挤到第 4 名之后（doc-30 的真值是文件，
	// 用户要的也是"哪份文件"，不是"同一份文件的第 3 段"）。
	OutPerFile int
	// K RRF 的排名平滑常数（0 → 默认 docRRFK）。
	//
	// 为什么可调：k 越小越"只看头部名次"，k 越大两路越接近平均。60 是通用默认，
	// 但这份语料是 5810 段里的 20 条候选（名次 1~20 相差不到 30%），60 会把
	// 名次差异压得几乎不存在 —— 实测扫描见 bench-tuning §110。
	K float64
}

// VecInfo 这一轮向量路发生了什么 —— `doc find --json` 原样输出，降级永不静默。
type VecInfo struct {
	State  string  `json:"vector"`        // used | skipped
	Why    string  `json:"why,omitempty"` // shape | unconfigured | timeout | notbuilt | off
	Hits   int     `json:"vec_hits,omitempty"`
	Weight float64 `json:"weight,omitempty"`
}

// FindWith 在 Find 之上加一条向量路，加权 RRF 融合。
//
// 边界（方案 §2.3 写死，别顺手改）：
//   - **只在 `doc find` 这条路上用**：`Find` 保持纯 FTS，`MNEMO_DOC_TAIL` 注入尾部仍然只走它
//     （对话主链路上不加这 30 ms，收益也还没量）；
//   - 形状门复用 `rank.SkipDeep`：精确标识符/代码行/随机串本来就在词法路上答得最好，
//     送给 embedding 只会把"这一行代码在哪"换成"语义相近的一段"。
func FindWith(db *store.DB, query string, limit int, opt VecOpt) ([]Hit, VecInfo, error) {
	info := VecInfo{State: "skipped", Weight: opt.Weight}
	if opt.Weight <= 0 {
		hits, err := Find(db, query, limit)
		info.Why = "off"
		return hits, info, err
	}
	if skip, _ := rank.SkipDeep(query); skip {
		hits, err := Find(db, query, limit)
		info.Why = "shape"
		return hits, info, err
	}
	if limit <= 0 {
		limit = 8
	}

	// 向量路：查询向量化（超时/服务不在线 → 静默退回纯 FTS，但要留为什么）
	timeout := opt.Timeout
	if timeout <= 0 {
		timeout = 300 * time.Millisecond
	}
	client := opt.Client
	if client == nil {
		cfg := vector.ResolveConfig(db)
		if !cfg.Configured() {
			hits, err := Find(db, query, limit)
			info.Why = "unconfigured"
			return hits, info, err
		}
		client = vector.New(cfg.URL, cfg.Model, timeout).WithKey(cfg.Key)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	qv, err := client.Embed(ctx, []string{vecQueryText(query)})
	if err != nil || len(qv) != 1 {
		hits, ferr := Find(db, query, limit)
		info.Why = vecFailWhy(err)
		return hits, info, ferr
	}

	set, err := db.LoadDocVectors(client.Model())
	if err != nil {
		hits, ferr := Find(db, query, limit)
		info.Why = "notbuilt"
		return hits, info, ferr
	}
	if set.N() == 0 {
		hits, ferr := Find(db, query, limit)
		info.Why = "notbuilt"
		return hits, info, ferr
	}
	vecHits := set.TopChunks(qv[0], docVecMin, docVecTop, docVecPerDoc)
	k := docRRFK
	if opt.K > 0 {
		k = opt.K
	}

	fts, err := ftsRanked(db, query, docCosGate)
	if err != nil {
		return nil, info, err
	}

	// 融合：chunk id → 分数。两路都乘**文件角色权重**（A1 的增益不能因为换成 RRF 就丢掉），
	// FTS 路另乘原文命中倍率。为什么要给向量路也乘角色权重：`*_test.go` 的注释与正文
	// 语义上和服务代码几乎一样，向量路自己分不出"回答"与"陪跑"—— 实测真实提问
	// `how do I set the vector timeout` 的向量首条就是 `cmd/mnemo/ui_captest_test.go`。
	type cand struct {
		hit   Hit
		score float64
	}
	cands := map[int64]*cand{}
	var order []int64
	for _, h := range fts {
		c := &cand{hit: h}
		cands[h.ChunkID] = c
		order = append(order, h.ChunkID)
	}
	// 只在向量路出现的段：先补齐文件与文本（角色权重和输出都要用），再参与打码
	var vecIDs []int64
	vecRank := map[int64]int{}
	for i, s := range vecHits {
		id, perr := strconv.ParseInt(s.ID, 10, 64)
		if perr != nil {
			continue
		}
		vecRank[id] = i + 1
		if _, ok := cands[id]; ok {
			continue
		}
		vecIDs = append(vecIDs, id)
		order = append(order, id)
	}
	if len(vecIDs) > 0 {
		chunks, docRows, err := db.DocChunksByIDs(vecIDs)
		if err != nil {
			return nil, info, err
		}
		for _, id := range vecIDs {
			ch, ok := chunks[id]
			doc, dok := docRows[ch.DocID]
			if !ok || !dok {
				continue // 段已删（索引重建过）：直接不出
			}
			cands[id] = &cand{hit: Hit{ChunkID: id, DocID: doc.ID, Rel: doc.Rel, Lang: doc.Lang,
				LineFrom: ch.LineFrom, LineTo: ch.LineTo, Text: ch.Text}}
		}
	}
	norm := store.Normalize(query)
	for i, id := range order {
		c := cands[id]
		if c == nil {
			continue
		}
		rw := roleWeight(c.hit.Rel, c.hit.Text)
		score := 0.0
		if i < len(fts) && fts[i].ChunkID == id {
			mult := rw
			if phraseHit(norm, c.hit.Text) {
				mult *= docPhraseBonus
			}
			score += mult / (k + float64(i+1))
		}
		if vr, ok := vecRank[id]; ok {
			score += opt.Weight * rw / (k + float64(vr))
		}
		c.score = score
	}

	out := make([]Hit, 0, len(cands))
	for _, id := range order {
		c, ok := cands[id]
		if !ok {
			continue
		}
		h := c.hit
		h.Score = c.score
		out = append(out, h)
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Score != out[b].Score {
			return out[a].Score > out[b].Score
		}
		if out[a].Rel != out[b].Rel {
			return out[a].Rel < out[b].Rel
		}
		return out[a].LineFrom < out[b].LineFrom
	})
	if opt.OutPerFile > 0 {
		per := map[string]int{}
		kept := out[:0]
		for _, h := range out {
			if per[h.Rel] >= opt.OutPerFile {
				continue
			}
			per[h.Rel]++
			kept = append(kept, h)
		}
		out = kept
	}
	if len(out) > limit {
		out = out[:limit]
	}
	info.State, info.Why, info.Hits = "used", "", len(vecHits)
	return out, info, nil
}

// vecQueryText 查询侧加 Qwen3-Embedding 的检索指令（**只加在查询上，文档侧不加**）。
//
// 依据（§110 实测）：同一条跨语言问，加了指令后 doc-30 的跨语言类 hit@3 从 2/8 → 5/8，
// 总 hit@3 15 → 20。文档侧不加指令是这类模型的既定用法（指令描述"这是什么查询"，
// 只对查询有意义）；两边都加反而把文档当成了查询。
const vecQueryPrefix = "Given a search query, retrieve relevant passages that answer the query\nQuery: "

func vecQueryText(q string) string { return vecQueryPrefix + q }

// docVecMin 向量路入闸的余弦下限。0 = 不设闸：RRF 只看名次，弱候选最多贡献
// 一个很小的 1/(k+rank)，不会把 FTS 的答案顶掉，加闸反而要多调一个参数。
const docVecMin = 0.0

// docVecTop 向量路取前多少名参与融合（与 FTS 路的候选上限 20 对齐）。
const docVecTop = 20

// docVecPerDoc 向量路每份文件最多贡献几段（0 = 不限）。
//
// 依据（§110 扫描）：不限时同一份文件的十几个相邻段会占满候选，跨语言问的答案
// 在另一份文件里，永远拿不到名次。2 段既保住"同一文件的不同小节"，又不让它垄断。
const docVecPerDoc = 2

// vecFailWhy 把失败归因成报告里的 why（超时与"服务不在线/报错"对用户的含义不同：
// 前者调大 MNEMO_DOC_VECTOR_TIMEOUT_MS，后者要去看服务）。
func vecFailWhy(err error) string {
	if err == nil {
		return "error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "error"
}
