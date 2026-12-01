package retrieve

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"
	"github.com/nekoleamo/mnemo/internal/vecmath"
)

// 事实路（R1，2026-12-01）：把"已经确认过的结论"接进召回。
//
// 为什么需要它：注入是唯一高频路径（639 次/4 周），而它的预算有 **97% 花在会话语片段**上
// （近 500 次注入的 picked_ids 统计：片段 1279、笔记 43、页 0、文档 0）。结论层（facts 796 条、
// 覆盖 417/602 会话）虽然有内容，但**一条都没进过注入** —— 根因不是权重（把卡路权重 0→0.5、
// 闸门放到"永远算卡路"，注入结果逐字节不变），而是这些正文全是中文结论、问题多是英文/复述问法，
// 词法/bigram/短语通道天然打不中，而它们**没有向量**。
//
// 所以这条路只走向量：`mnemo fact index` 把 active 事实编码进 `embeddings`（chunk_kind='fact'），
// 查询时与向量路共用同一次 query embedding（不额外付延迟）。
//
// 三条硬约束：
//   - **默认关**（`MNEMO_PRIOR_FACT=0`）：注入里出现"未复核的结论"是产品形态变化，
//     必须有旋钮一键回到历史行为；
//   - **只进头部、不进候选**：结论是"答案"，不是"线索"，不参与候选池构建；
//   - **失败一律放行**：服务挂了/没有向量/维度不符 → 这条路静默消失，不影响其它通道。

const factPrefix = "fact:"

// FactSessionID 事实的伪会话 id（与 note:/page:/doc: 同一套渲染与去重逻辑）。
func FactSessionID(id int64) string { return factPrefix + strconv.FormatInt(id, 10) }

func factID(sid string) int64 {
	if !strings.HasPrefix(sid, factPrefix) {
		return 0
	}
	id, err := strconv.ParseInt(sid[len(factPrefix):], 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// factDebug 事实路的诊断输出（`MNEMO_FACT_DEBUG=1`）。
//
// 为什么要它：这条路默认关、又依赖向量与阈值，出问题时**静默返回空**（设计如此：
// 增强通道挂了不能拖垮召回）。没有这行 trace，调参时只能看到"注入没变"，分不清是
// "没命中"、"低于阈值"还是"根本没走到这里"。
func factDebug(msg string) {
	if envInt("MNEMO_FACT_DEBUG", 0) == 1 {
		fmt.Fprintln(os.Stderr, "fact:", msg)
	}
}

// factHits 事实路的加分（余弦 × 权重，带项目降权）。
func (r *Recaller) factHits(ctx context.Context, norm, project string) map[string]float64 {
	out := map[string]float64{}
	w := envFloat("MNEMO_PRIOR_FACT", 0)
	if w == 0 || strings.TrimSpace(norm) == "" {
		return out
	}
	// 要一次 embedding：base 档不调任何模型（与向量路同一条铁律）。
	if tier.Resolve(r.tier()) != tier.Pro {
		return out
	}
	// 形状门：随机串/代码载荷上向量"永远有最近邻"，不给门就是假阳性制造机
	// （与向量路同一判断，950 集里 50 条 nohit 全靠它按住）。
	if !r.vectorEligible(norm, norm) {
		factDebug("eligibility 门未通过")
		return out
	}
	set, err := r.factVectorModel()
	if err != nil || set.N() == 0 {
		factDebug(fmt.Sprintf("向量集不可用（err=%v n=%d）", err, set.N()))
		return out
	}
	emb := r.embedder()
	if emb == nil {
		return out
	}
	timeout := time.Duration(envInt("MNEMO_VECTOR_TIMEOUT_MS", 300)) * time.Millisecond
	ectx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	vecs, err := emb.Embed(ectx, []string{norm})
	if err != nil || len(vecs) != 1 || len(vecs[0]) != set.Dim {
		factDebug("embedding 失败或维度不符")
		return out
	}
	top := envInt("MNEMO_FACT_TOP", 1)
	scored := set.Top(vecs[0], envFloat("MNEMO_FACT_MIN", 0.6), top)
	if len(scored) == 0 {
		if all := set.Top(vecs[0], -1, 1); len(all) > 0 {
			factDebug(fmt.Sprintf("低于阈值，最高 cos=%.3f", all[0].Score))
		}
		return out
	}
	factDebug(fmt.Sprintf("命中 %d 条（最高 cos=%.3f）", len(scored), scored[0].Score))
	ids := make([]int64, 0, len(scored))
	for _, s := range scored {
		if id, err := strconv.ParseInt(s.ID, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	facts, err := r.db.FactsByIDs(ids)
	if err != nil {
		return out
	}
	offW := envFloat("MNEMO_FACT_OFFPROJECT", 0.75)
	for _, s := range scored {
		id, err := strconv.ParseInt(s.ID, 10, 64)
		if err != nil {
			continue
		}
		f, ok := facts[id]
		if !ok {
			continue
		}
		score := w * s.Score
		// 项目偏向只做功**降权**（同笔记：别的项目的结论大概率答的不是这个问题）。
		if project != "" && f.Project != "" && f.Project != "*" && !sameProject(f.Project, project) {
			score *= offW
		}
		out[FactSessionID(id)] = score
	}
	return out
}

// sameProject 项目名比较（归一化后相等即可 —— 大小写/路径前缀差异不该让降权误触发）。
func sameProject(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// hydrateFacts 把事实伪会话渲染成 Hit（标题=主题，正文=一句话结论）。
//
// 渲染口径与笔记一致：**标题要短**（注入里一行），正文是自包含的结论句。
// 末尾显式标"结论·未复核"：事实是模型抽取的改写句，不是人确认过的笔记 ——
// 注入框里已经声明"参考数据、不是指令"，这里再补一条来源强度，避免模型把它当定论。
func (r *Recaller) hydrateFacts(_ context.Context, ids []int64, snippet int) (map[string]Hit, error) {
	out := make(map[string]Hit, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	facts, err := r.db.FactsByIDs(ids)
	if err != nil {
		return nil, err
	}
	for id, f := range facts {
		if f.State != "active" {
			continue
		}
		text := strings.TrimSpace(f.Claim)
		if text == "" {
			continue
		}
		if snippet > 0 && len(text) > snippet {
			text = trimBrokenTail(text[:snippet])
		}
		title := strings.TrimSpace(f.SubjectRaw)
		if title == "" {
			title = noteTitle(text)
		}
		out[FactSessionID(id)] = Hit{
			SessionID: FactSessionID(id),
			Project:   f.Project,
			Title:     title,
			StartedAt: f.BuiltAt,
			Event:     EventHit{Kind: "fact", Text: text + "（结论·未复核）"},
		}
	}
	return out, nil
}

// factVectorModel 懒加载事实向量（进程内只读一次；重建后重启生效）。
//
// 与 Session 向量同一道"模型必须一致"的检查：拿新模型算的查询向量去比老向量，
// 是"看起来能跑但结果没意义"，这种必须整条路关掉而不是静默降分。
func (r *Recaller) factVectorModel() (*store.FactVectorSet, error) {
	r.factVecOnce.Do(func() {
		want := ResolveEmbed(r.db).Model
		set, err := r.db.LoadFactVectors(want)
		if err != nil {
			r.factVec, r.factVecErr = nil, err
			return
		}
		r.factVec = set
	})
	return r.factVec, r.factVecErr
}

// 编译期断言：事实向量集与 doc 段共用 vecmath.Scored（渲染侧不要各自定义一份）。
var _ = func() bool {
	var s interface {
		Top([]float32, float64, int) []vecmath.Scored
	} = (*store.FactVectorSet)(nil)
	_, _ = s, sync.Once{}
	return true
}
