// Package ranker 便宜的会话级重排器：把手调的 RRF + 先验换成**学出来的线性打分**。
//
// 为什么需要它（docs/bench-tuning.md §43/§48）：listwise 重排把 paraphrase-60 的 hit@1
// 从 15 拉到 43，但 16.5 s/查询进不了主链路。它之所以有效，是因为模型在做"会话级判断"。
// 于是自然的问题：**能不能把这份判断压成一个 20 ms 的线性打分器？**
//
// 设计上刻意保守：
//   - 特征只用召回**已经算出来的东西**（RRF 分、每路命中、标题重叠、命中数、近因…），
//     不新增任何查询通道 —— 否则"效果来自新信号"而不是"重排"；
//   - 候选集就是现有召回的前 20 条（与 `--deep` 同一口径），只重排不扩召回；
//   - 模型是逻辑回归（特征标准化 + L2），训练用 SGD，**纯 Go 零依赖**，权重可导出成 JSON。
//
// 训练信号用**评测集真值**而不是模型偏好：真值更干净，而且不需要 3 小时免费通道
// （这正是"离线蒸馏"的前置条件被绕开的地方 —— 见 docs/bench-tuning.md §50）。
package ranker

import (
	"math"
	"sort"
	"strings"
)

// Feature 一条候选的特征向量（顺序即权重顺序，改顺序必须重训）。
//
// 全部是"召回已经有的量"：没有一条需要额外查库或调模型。
type Feature struct {
	SessionID string
	// RRF 分（log 后入模：它跨查询量纲差一个数量级）
	LogScore float64
	// 各路是否命中（0/1）
	Fts, Cjk, Trgm, Cnt, Note, Synth, Vector, Page, Card, Doc float64
	// 命中事件数的 log
	LogMatches float64
	// 标题与查询的 token 覆盖率（0~1）
	TitleOverlap float64
	// 标题长度（字符，log）
	LogTitleLen float64
	// 项目与查询的项目一致（0/1）
	ProjectMatch float64
	// 近因：越新越大（0~1），半衰期 30 天
	Recency float64
	// 该会话事件总数（log）
	LogEvents float64
	// 代表事件是工具调用/工具输出（0/1）：这类片段对"回答问题"几乎没有信息
	Toolish float64
	// VecCos 查询向量与该会话向量的余弦（pro 档才有；base 档恒 0）
	VecCos float64
}

// Names 特征名（导出、调试、权重表都用它，顺序必须与 Row 一致）。
var Names = []string{
	"log_score", "fts", "cjk", "trgm", "cnt", "note", "synth", "vector", "page", "card", "doc",
	"log_matches", "title_overlap", "log_title_len", "project_match", "recency", "log_events", "toolish",
	"vec_cos",
}

// Row 把一个 Feature 摊成与 Names 同序的向量。
func (f Feature) Row() []float64 {
	return []float64{
		f.LogScore, f.Fts, f.Cjk, f.Trgm, f.Cnt, f.Note, f.Synth, f.Vector, f.Page, f.Card, f.Doc,
		f.LogMatches, f.TitleOverlap, f.LogTitleLen, f.ProjectMatch, f.Recency, f.LogEvents, f.Toolish,
		f.VecCos,
	}
}

// Model 逻辑回归：y = σ(w·x + b)。分数仅用于排序，不需要概率校准。
type Model struct {
	Weights []float64 `json:"weights"`
	Bias    float64   `json:"bias"`
	Mean    []float64 `json:"mean"` // 训练集均值（标准化用；不存就无法复现）
	Std     []float64 `json:"std"`
}

// Score 一条候选的打分（标准化 → 线性 → sigmoid；排序只需要单调，sigmoid 可省但要保证一致性）。
func (m *Model) Score(f Feature) float64 {
	x := f.Row()
	if len(m.Weights) != len(x) {
		return 0
	}
	var z float64
	for i := range x {
		x[i] = standardize(x[i], m.Mean, m.Std, i)
		z += m.Weights[i] * x[i]
	}
	return z + m.Bias
}

func standardize(v float64, mean, std []float64, i int) float64 {
	if i >= len(mean) || i >= len(std) {
		return v
	}
	if std[i] == 0 {
		return v - mean[i]
	}
	return (v - mean[i]) / std[i]
}

// Sample 一条训练样本。
type Sample struct {
	X     Feature
	Label int // 1 = 期望会话
}

// TrainOptions 训练参数。
type TrainOptions struct {
	Epochs int     // 默认 200
	LR     float64 // 学习率，默认 0.15
	L2     float64 // 权重衰减，默认 1e-3
}

// Train 训练逻辑回归（SGD + 特征标准化 + L2）。
//
// 为什么用 SGD 而不是牛顿法/坐标上升：样本量级是"几千条 × 18 维"，SGD 200 轮在毫秒级，
// 而且不需要引入线性代数依赖。收敛质量对这个用途（只用于排序）足够了。
// 顺序固定（不打乱）：同一份数据两次训练结果必须一模一样，否则权重不可复现。
func Train(samples []Sample, opt TrainOptions) *Model {
	if opt.Epochs <= 0 {
		opt.Epochs = 200
	}
	if opt.LR <= 0 {
		opt.LR = 0.15
	}
	if opt.L2 <= 0 {
		opt.L2 = 1e-3
	}
	if len(samples) == 0 {
		return &Model{}
	}
	d := len(Names)
	m := &Model{Weights: make([]float64, d), Mean: make([]float64, d), Std: make([]float64, d)}

	// 标准化参数只从训练集估（用测试集估会泄漏）
	for _, s := range samples {
		x := s.X.Row()
		for i := range x {
			m.Mean[i] += x[i]
		}
	}
	for i := range m.Mean {
		m.Mean[i] /= float64(len(samples))
	}
	for _, s := range samples {
		x := s.X.Row()
		for i := range x {
			dx := x[i] - m.Mean[i]
			m.Std[i] += dx * dx
		}
	}
	for i := range m.Std {
		m.Std[i] = math.Sqrt(m.Std[i] / float64(len(samples)))
	}

	// 正负样本极不平衡（每查询 20 条里 1 条是答案）→ 正样本加权，否则模型会全判 0。
	pos, neg := 0, 0
	for _, s := range samples {
		if s.Label == 1 {
			pos++
		} else {
			neg++
		}
	}
	posW := 1.0
	if pos > 0 && neg > 0 {
		posW = float64(neg) / float64(pos)
		if posW > 20 {
			posW = 20 // 别让一个答案顶二十条噪声，梯度会炸
		}
	}

	for epoch := 0; epoch < opt.Epochs; epoch++ {
		lr := opt.LR / (1 + float64(epoch)*0.01)
		for _, s := range samples {
			x := s.X.Row()
			for i := range x {
				x[i] = standardize(x[i], m.Mean, m.Std, i)
			}
			z := m.Bias
			for i := range x {
				z += m.Weights[i] * x[i]
			}
			p := sigmoid(z)
			w := 1.0
			if s.Label == 1 {
				w = posW
			}
			g := w * (p - float64(s.Label))
			for i := range x {
				m.Weights[i] -= lr * (g*x[i] + opt.L2*m.Weights[i])
			}
			m.Bias -= lr * g
		}
	}
	return m
}

func sigmoid(z float64) float64 {
	if z < -30 {
		return 1e-13
	}
	if z > 30 {
		return 1 - 1e-13
	}
	return 1 / (1 + math.Exp(-z))
}

// Rank 按模型分数重排（同分保持原序：`sort.SliceStable`）。
func (m *Model) Rank(feats []Feature) []Feature {
	out := append([]Feature(nil), feats...)
	scores := make(map[string]float64, len(out))
	for _, f := range out {
		scores[f.SessionID] = m.Score(f)
	}
	sort.SliceStable(out, func(a, b int) bool {
		return scores[out[a].SessionID] > scores[out[b].SessionID]
	})
	return out
}

// TitleOverlap 查询与标题的 token 覆盖率（0~1）。
//
// 用"查询 token 有多少出现在标题里"而不是 Jaccard：标题通常比查询长，
// Jaccard 会把"短查询命中长标题"压得很低，而这个信号的方向恰恰是越完整越好。
func TitleOverlap(queryTokens, titleTokens []string) float64 {
	if len(queryTokens) == 0 {
		return 0
	}
	have := map[string]struct{}{}
	for _, t := range titleTokens {
		have[t] = struct{}{}
	}
	hit := 0
	for _, t := range queryTokens {
		if _, ok := have[t]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(queryTokens))
}

// HasLane 命中列表里是否包含某一路（前缀匹配：cjk / cjk_cnt 都算 cjk）。
func HasLane(lanes []string, name string) float64 {
	for _, l := range lanes {
		if l == name || strings.HasPrefix(l, name+"_") {
			return 1
		}
	}
	return 0
}

// VecCos 向量余弦特征（pro 档 embedding 可用时才有；base 档恒为 0）。
//
// 它不进 Row 的顺序表里 —— 见 Feature.Row 的注释：**加特征必须重训**。
// 这里用"追加在末尾、模型维度允许时使用"的方式保持向后兼容。
func (f Feature) WithVecCos(cos float64) Feature {
	f.VecCos = cos
	return f
}
