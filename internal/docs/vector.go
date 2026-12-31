package docs

import (
	"context"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/vecmath"
	"github.com/nekoleamo/mnemo/internal/vector"
)

// 文档段向量（A2，pro 档）：离线把 5810 段文本喂给 embedding 服务，落成 int8 向量。
//
// 三个约束（方案 §2.3）：
//  1. 只在 `doc find` 内部融合，**绝不进会话召回**（混排会让精确集 858→783）；
//  2. int8 + 每段 scale（float32 是 23.5 MB，顶穿 96 MiB 堆上限）；
//  3. 派生数据：`--rebuild` / `doc vector clear` 必须能把规则改后的结果整体重算。
//
// 增量按 `docs.mtime + docs.bytes` 判"文件没变就跳过"（水位存在 meta.docvec_state）。
// 为什么不是"这个段有没有向量"：切段/归一化规则一改，段的文本变了而 chunk 行会被重建，
// 光看"有向量"会留下旧规则算的向量（A1 那轮踩过同一个坑，见 bench-tuning §106）。

// BuildOpt 建文档向量的一次运行参数。
type BuildOpt struct {
	Batch int // 每次请求多少段（默认 16）
	// Limit 本次最多**新建多少文件**的向量（0 = 不限）。
	//
	// 注意口径：不是"只看前 N 个文件"，而是"建够 N 个就停"。维护是顺带跑的，
	// 一次补太多会让某一轮突然变成十分钟；按"建够就停"分轮补齐，下次从还没建的继续。
	Limit int
	Force bool // 忽略水位，全部重算（**改了切段/文本归一化规则必须用它**）
	// Rebuild 先清空整张 doc 段向量表再建（换模型/换维度时用）。
	Rebuild bool
	Out     io.Writer // 进度（每 25 个文件一行）
}

// BuildResult 一次建向量的结果。
type BuildResult struct {
	Docs    int // 实际建了向量的文件数
	Skipped int // 水位命中跳过的文件数
	Chunks  int // 写入的段数
	Dim     int
	Elapsed time.Duration
}

// BuildVectors 增量/全量建文档段向量。
//
// 失败就停：embedding 服务报错时继续跑只会写进一堆零向量，而下一次增量会因为
// 水位已推进而**永远不再重算它们**。所以状态（水位）只在整批成功后才推进。
func BuildVectors(ctx context.Context, db *store.DB, client *vector.Client, opt BuildOpt) (BuildResult, error) {
	var res BuildResult
	t0 := time.Now()
	if client == nil || client.Unconfigured() {
		return res, fmt.Errorf("还没配 embedding 目标：mnemo model set embed_url/embed_model（或 --url/--model）")
	}
	if opt.Batch <= 0 {
		opt.Batch = 16
	}
	// 负 limit 会让下面的 `opt.Limit > 0` 判断失效、静默变成"全部"
	// （2026-12-31 审查 · class=flag-silent-override）。
	if opt.Limit < 0 {
		return res, fmt.Errorf("limit 不能为负数（0=全部）：得到 %d", opt.Limit)
	}
	model := client.Model()
	// 先清孤儿：`doc rm` / 重建索引会换 chunk id，不清理会让覆盖率数字永远对不上
	// （它们不参与余弦 —— LoadDocVectors 会 JOIN 过滤 —— 但 `vector stats` 会撒谎）。
	if _, err := db.PruneDocVectors(); err != nil {
		return res, err
	}
	state := db.DocVectorState(model)
	if opt.Rebuild {
		if _, err := db.ClearDocVectors(); err != nil {
			return res, err
		}
		state = store.DocVecState{Model: model, Files: map[string]string{}}
	}

	all, err := db.ListDocs("", 1_000_000)
	if err != nil {
		return res, err
	}
	for _, doc := range all {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if opt.Limit > 0 && res.Docs >= opt.Limit {
			break
		}
		fp := fmt.Sprintf("%d:%d", doc.MTime, doc.Bytes)
		if !opt.Force && state.Files[strconv.FormatInt(doc.ID, 10)] == fp {
			res.Skipped++
			continue
		}
		chunks, err := db.DocChunksOfDoc(doc.ID)
		if err != nil {
			return res, fmt.Errorf("%s/%s: %w", doc.Root, doc.Rel, err)
		}
		if len(chunks) == 0 {
			state.Files[strconv.FormatInt(doc.ID, 10)] = fp
			continue
		}
		for start := 0; start < len(chunks); start += opt.Batch {
			end := start + opt.Batch
			if end > len(chunks) {
				end = len(chunks)
			}
			texts := make([]string, 0, end-start)
			for _, c := range chunks[start:end] {
				texts = append(texts, chunkEmbedText(doc.Rel, c))
			}
			vecs, err := client.Embed(ctx, texts)
			if err != nil {
				return res, fmt.Errorf("%s/%s 第 %d~%d 段: %w", doc.Root, doc.Rel, start+1, end, err)
			}
			if len(vecs) != len(texts) {
				return res, fmt.Errorf("%s/%s: 返回 %d 条向量，请求 %d 条", doc.Root, doc.Rel, len(vecs), len(texts))
			}
			rows := make([]store.DocVectorRow, 0, len(vecs))
			for i, v := range vecs {
				if res.Dim == 0 {
					res.Dim = len(v)
				}
				if len(v) != res.Dim {
					return res, fmt.Errorf("%s: 维度 %d 与首条 %d 不一致（服务换了模型？）",
						doc.Rel, len(v), res.Dim)
				}
				q, scale := quantizeNormalized(v)
				rows = append(rows, store.DocVectorRow{ChunkID: chunks[start+i].ID, Vec: q, Scale: scale})
			}
			if err := db.SaveDocVectors(model, rows, true); err != nil {
				return res, err
			}
			res.Chunks += len(rows)
		}
		state.Files[strconv.FormatInt(doc.ID, 10)] = fp
		res.Docs++
		if opt.Out != nil && res.Docs%25 == 0 {
			fmt.Fprintf(opt.Out, "  …%d 个文件 / %d 段\n", res.Docs, res.Chunks)
		}
	}
	state.Model = model
	state.BuiltAt = store.NowMS()
	if err := db.SaveDocVectorState(state); err != nil {
		return res, err
	}
	res.Elapsed = time.Since(t0)
	return res, nil
}

// chunkEmbedText 一段要送进 embedding 的文本：路径（弱信号但跨语言时很值钱）+ 面包屑 + 正文。
//
// 面包屑落库时是 bigram 形态（unicode61 的要求），对 embedding 来说只是多了空格，
// 词的边界反而更清楚 —— 不需要为了它再存一份原文。
func chunkEmbedText(rel string, c store.DocChunk) string {
	var b strings.Builder
	b.WriteString(rel)
	if h := strings.TrimSpace(c.Heading); h != "" {
		b.WriteString("\n")
		b.WriteString(h)
	}
	b.WriteString("\n")
	b.WriteString(c.Text)
	s := b.String()
	// 0.6B 的上下文够长，但单段本来 ≤1200 字节；这里只防极端值（切段参数被改大）。
	if len(s) > 4000 {
		s = s[:4000]
	}
	return s
}

// quantizeNormalized 先归一化再量化：这样余弦就退化成整数点积，只有 scale 一个误差源。
func quantizeNormalized(v []float32) ([]int8, float32) {
	norm := 0.0
	for _, f := range v {
		norm += float64(f) * float64(f)
	}
	if norm == 0 {
		return make([]int8, len(v)), 0
	}
	norm = math.Sqrt(norm)
	unit := make([]float32, len(v))
	for i, f := range v {
		unit[i] = float32(float64(f) / norm)
	}
	return vecmath.QuantizeInt8(unit)
}
