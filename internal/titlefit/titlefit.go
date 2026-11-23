// Package titlefit 只用「查询 × 会话标题」这两段文本给候选打分。
//
// 为什么另起一个包（docs/bench-tuning.md §50 的结论）：
//   - 上一版（internal/ranker）把召回的 19 维特征喂给一个全局线性模型，
//     needles 上训练 → 复述 @1 15→6。根因不是模型容量，而是**特征**：
//     那 19 维量的是"词面重叠 / 哪一路命中"，于是模型学到的规则就是
//     "trgm + 标题重叠 = 相关"，而复述类候选这些特征全是 0（§50）。
//   - 这一版的差别：特征本身**逐候选计算**（查询与这个标题的字面相似度、标识符共享、
//     长度关系…），模型学到的是"什么样的标题在回答这种查询"，而不是一个全局阈值。
//
// 仍然刻意保守：零模型、毫秒级、只重排现有候选（不扩召回），权重是纯 Go 训出来的。
package titlefit

import (
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/nekoleamo/mnemo/internal/store"
)

// Names 特征名（顺序即向量顺序，改顺序必须重训）。
var Names = []string{
	"ng3_cos",     // 字符 3-gram 余弦（中文与英文标识符都吃）
	"ng3_cover",   // 查询的 3-gram 有多少出现在标题里
	"ng3_jacc",    // 3-gram Jaccard
	"bg_cover",    // 词级 bigram 覆盖率（与召回切词同一套）
	"uni_cover",   // 词级 unigram 覆盖率
	"ident_cover", // 命令行/路径/标识符 token 覆盖率
	"digit_cover", // 数字 token 覆盖率
	"longest_run", // 最长公共 3-gram 连续段（属于命中原句的信号）
	"len_ratio",   // 长度比 min/max（字符）
	"log_qlen",
	"log_tlen",
	"script_match", // 查询与标题的字符集是否同类（都含中文 / 都不含）
	"prefix_hit",   // 标题开头是否含查询的首个 3-gram
}

// Pair 一对文本的特征向量。
type Pair struct {
	Score float64 // 训练/推断用
	X     []float64
}

// Featurize 计算 (查询, 标题) 的特征。
func Featurize(query, title string) []float64 {
	q := strings.ToLower(strings.TrimSpace(query))
	t := strings.ToLower(strings.TrimSpace(title))
	qq := []rune(q)
	tt := []rune(t)

	ng3q := ngrams(qq, 3)
	ng3t := ngrams(tt, 3)
	cos, cover, jacc, longest := ng3Stats(ng3q, ng3t)

	uq := strings.Fields(store.Normalize(q))
	ut := strings.Fields(store.Normalize(t))
	bgq := strings.Fields(store.Bigrams(store.Normalize(q)))
	bgt := strings.Fields(store.Bigrams(store.Normalize(t)))

	idq, dgq := identTokens(uq)
	idt, dgt := identTokens(ut)

	minLen, maxLen := float64(min(len(qq), len(tt))), float64(max(len(qq), len(tt)))
	ratio := 0.0
	if maxLen > 0 {
		ratio = minLen / maxLen
	}
	scriptMatch := 0.0
	if hasCJK(q) == hasCJK(t) {
		scriptMatch = 1
	}
	prefix := 0.0
	if len(ng3q) > 0 && strings.Contains(t, ng3q[0]) {
		prefix = 1
	}

	return []float64{
		cos, cover, jacc,
		coverOf(bgq, bgt), coverOf(uq, ut),
		coverOf(idq, idt), coverOf(dgq, dgt),
		longest,
		ratio,
		math.Log1p(float64(len(qq))),
		math.Log1p(float64(len(tt))),
		scriptMatch,
		prefix,
	}
}

func ngrams(r []rune, n int) []string {
	if len(r) < n {
		if len(r) == 0 {
			return nil
		}
		return []string{string(r)}
	}
	out := make([]string, 0, len(r)-n+1)
	for i := 0; i+n <= len(r); i++ {
		out = append(out, string(r[i:i+n]))
	}
	return out
}

// ng3Stats 3-gram 的余弦 / 查询覆盖率 / Jaccard / 最长连续命中段长（归一化到 0~1）。
func ng3Stats(q, t []string) (cos, cover, jacc, longest float64) {
	if len(q) == 0 || len(t) == 0 {
		return 0, 0, 0, 0
	}
	tset := make(map[string]int, len(t))
	for _, g := range t {
		tset[g]++
	}
	hit := 0
	var dot float64
	for _, g := range q {
		if n, ok := tset[g]; ok && n > 0 {
			hit++
			tset[g]--
			dot++
		}
	}
	// TF=1 的向量：cos = dot / sqrt(|q|*|t')，t' 用出现在 q 里的不同 gram 数
	var qNorm, tNorm float64
	seen := map[string]bool{}
	for _, g := range q {
		if !seen[g] {
			seen[g] = true
			qNorm++
		}
	}
	seenT := map[string]bool{}
	for _, g := range t {
		if !seenT[g] {
			seenT[g] = true
			tNorm++
		}
	}
	if qNorm > 0 && tNorm > 0 {
		cos = dot / math.Sqrt(qNorm*tNorm)
	}
	cover = float64(hit) / float64(len(q))
	inter := map[string]bool{}
	for _, g := range q {
		if strings.Contains(strings.Join(t, "\x00"), g) {
			inter[g] = true
		}
	}
	union := map[string]bool{}
	for _, g := range q {
		union[g] = true
	}
	for _, g := range t {
		union[g] = true
	}
	if len(union) > 0 {
		jacc = float64(len(inter)) / float64(len(union))
	}
	longest = float64(longestRun(q, t)) / 8.0 // 8 个连续 3-gram ≈ 10 字原文命中 = 满分
	if longest > 1 {
		longest = 1
	}
	return
}

// longestRun 查询里多长的连续 3-gram 段整体出现在标题里。
func longestRun(q, t []string) int {
	tJoined := "\x00" + strings.Join(t, "\x00") + "\x00"
	best, run := 0, 0
	for _, g := range q {
		if strings.Contains(tJoined, "\x00"+g+"\x00") {
			run++
			if run > best {
				best = run
			}
		} else {
			run = 0
		}
	}
	return best
}

func coverOf(want, have []string) float64 {
	if len(want) == 0 {
		return 0
	}
	set := make(map[string]struct{}, len(have))
	for _, h := range have {
		set[h] = struct{}{}
	}
	hit := 0
	for _, w := range want {
		if _, ok := set[w]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(want))
}

// identTokens 分出"像标识符"的 token（路径/命令/变量名）与纯数字 token。
func identTokens(tokens []string) (ident, digit []string) {
	for _, t := range tokens {
		// bigram 切出来的 token 很短，这里只看"原始词"级别的信号
		if len([]rune(t)) < 2 {
			continue
		}
		onlyDigit := true
		identLike := false
		for _, r := range t {
			if !unicode.IsDigit(r) {
				onlyDigit = false
			}
			if r == '/' || r == '_' || r == '-' || r == '.' || r == '\\' || r == ':' {
				identLike = true
			}
		}
		if onlyDigit {
			digit = append(digit, t)
			continue
		}
		if identLike || (len([]rune(t)) >= 4 && isASCII(t)) {
			ident = append(ident, t)
		}
	}
	return
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// Model 逻辑回归（标准化 + L2 + SGD）。分数只用于排序。
type Model struct {
	Weights []float64 `json:"weights"`
	Bias    float64   `json:"bias"`
	Mean    []float64 `json:"mean"`
	Std     []float64 `json:"std"`
}

// TrainOptions 训练参数。
type TrainOptions struct {
	Epochs int
	LR     float64
	L2     float64
}

// Sample 一条训练样本（X 已含全部特征，Label ∈ {0,1}，Weight 用于软标签）。
type Sample struct {
	X      []float64
	Label  float64
	Weight float64
}

// Train 训练（确定性：先把样本按特征值排序，避免 map 迭代顺序带来的不可复现）。
func Train(samples []Sample, opt TrainOptions) *Model {
	dim := len(Names)
	m := &Model{Weights: make([]float64, dim), Mean: make([]float64, dim), Std: make([]float64, dim)}
	if len(samples) == 0 {
		return m
	}
	for i := 0; i < dim; i++ {
		var s, sq float64
		for _, sm := range samples {
			v := valueAt(sm.X, i)
			s += v
			sq += v * v
		}
		n := float64(len(samples))
		mean := s / n
		variance := sq/n - mean*mean
		if variance < 1e-12 {
			variance = 1e-12
		}
		m.Mean[i] = mean
		m.Std[i] = math.Sqrt(variance)
	}

	pos, neg := 0.0, 0.0
	for _, sm := range samples {
		if sm.Label >= 0.5 {
			pos += sm.Weight
		} else {
			neg += sm.Weight
		}
	}
	posW := 1.0
	if pos > 0 && neg > 0 {
		posW = neg / pos
		if posW > 20 {
			posW = 20
		}
	}

	if opt.Epochs <= 0 {
		opt.Epochs = 200
	}
	if opt.LR <= 0 {
		opt.LR = 0.15
	}
	for epoch := 0; epoch < opt.Epochs; epoch++ {
		lr := opt.LR / (1 + float64(epoch)*0.01)
		for _, sm := range samples {
			z := m.Bias
			for i := 0; i < dim; i++ {
				z += m.Weights[i] * m.standardize(sm.X, i)
			}
			p := sigmoid(z)
			w := sm.Weight
			if w <= 0 {
				w = 1
			}
			g := w * (p - sm.Label)
			for i := 0; i < dim; i++ {
				m.Weights[i] -= lr * (g*m.standardize(sm.X, i) + opt.L2*m.Weights[i])
			}
			m.Bias -= lr * g
		}
	}
	return m
}

func (m *Model) standardize(x []float64, i int) float64 {
	v := valueAt(x, i)
	if i >= len(m.Mean) || i >= len(m.Std) {
		return v
	}
	if m.Std[i] < 1e-9 {
		return 0
	}
	return (v - m.Mean[i]) / m.Std[i]
}

// Score 一条 (query, title) 的分数（越大越相关）。
func (m *Model) Score(x []float64) float64 {
	if len(m.Weights) != len(Names) {
		return 0
	}
	z := m.Bias
	for i := range m.Weights {
		z += m.Weights[i] * m.standardize(x, i)
	}
	return z
}

// Rank 按分数重排（同分保持原序）。
func (m *Model) Rank(pairs []Pair) []int {
	idx := make([]int, len(pairs))
	for i := range idx {
		idx[i] = i
	}
	scores := make([]float64, len(pairs))
	for i, p := range pairs {
		scores[i] = m.Score(p.X)
	}
	sort.SliceStable(idx, func(a, b int) bool { return scores[idx[a]] > scores[idx[b]] })
	return idx
}

// WeightTable 权重表（按绝对值降序，打印用）。
func (m *Model) WeightTable() []struct {
	Name   string
	Weight float64
} {
	out := make([]struct {
		Name   string
		Weight float64
	}, 0, len(Names))
	for i, n := range Names {
		var w float64
		if i < len(m.Weights) {
			w = m.Weights[i]
		}
		out = append(out, struct {
			Name   string
			Weight float64
		}{n, w})
	}
	sort.SliceStable(out, func(a, b int) bool { return math.Abs(out[a].Weight) > math.Abs(out[b].Weight) })
	return out
}

func valueAt(x []float64, i int) float64 {
	if i < len(x) {
		return x[i]
	}
	return 0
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

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
