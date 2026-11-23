package titlefit

import (
	"math"
	"testing"
)

// TestFeaturizeSelfVsUnrelated 自己比自己应该每一项都满，完全无关的标题应该接近 0。
func TestFeaturizeSelfVsUnrelated(t *testing.T) {
	q := "沙箱里跑构建脚本总失败 sandbox build failure"
	self := Featurize(q, q)
	other := Featurize(q, "给设计稿加一个暗色主题的切换按钮")
	for i, name := range Names {
		if self[i] < other[i] {
			t.Fatalf("特征 %s 自己比自己还低：self=%v other=%v", name, self[i], other[i])
		}
	}
	// 自比的几个关键项必须是 1
	for _, i := range []int{1, 2, 3, 4} { // cover / jacc / bg_cover / uni_cover
		if self[i] < 0.99 {
			t.Fatalf("特征 %s 自比应≈1，实际 %v", Names[i], self[i])
		}
	}
	if other[1] > 0.2 {
		t.Fatalf("无关标题不该有 3-gram 覆盖率：%v", other[1])
	}
}

// TestFeaturizeIdentifier 路径/标识符类查询靠 ident_cover 与数字覆盖区分。
func TestFeaturizeIdentifier(t *testing.T) {
	q := "internal/retrieve/retrieve.go 的 4711 行报错"
	hit := Featurize(q, "修 internal/retrieve/retrieve.go 里 4711 行的 panic")
	miss := Featurize(q, "调整召回排序权重")
	idx := indexOf("ident_cover")
	if hit[idx] <= miss[idx] {
		t.Fatalf("标识符覆盖没区分开：hit=%v miss=%v", hit[idx], miss[idx])
	}
}

func TestTrainSeparates(t *testing.T) {
	q := "把构建脚本改成增量索引"
	pos := Featurize(q, q)
	negs := [][]float64{
		Featurize(q, "给设计稿加暗色主题"),
		Featurize(q, "讨论一下下周的排期"),
		Featurize(q, "把 README 的截图换掉"),
	}
	var samples []Sample
	samples = append(samples, Sample{X: pos, Label: 1})
	for _, n := range negs {
		samples = append(samples, Sample{X: n, Label: 0})
	}
	m := Train(samples, TrainOptions{Epochs: 300, LR: 0.2, L2: 1e-4})
	if m.Score(pos) <= m.Score(negs[0]) {
		t.Fatalf("正样本没排到前面：%.3f vs %.3f", m.Score(pos), m.Score(negs[0]))
	}
	ranked := m.Rank([]Pair{{X: negs[0]}, {X: pos}, {X: negs[1]}})
	if ranked[0] != 1 {
		t.Fatalf("重排后正样本应在第 1 位，实际顺序 %v", ranked)
	}
}

// TestScoreBounded 分数不能因为 NaN/Inf 特征炸掉（标题里有异常字符时）。
func TestScoreBounded(t *testing.T) {
	m := Train([]Sample{{X: Featurize("a", "a"), Label: 1}, {X: Featurize("b", "c"), Label: 0}}, TrainOptions{})
	for _, s := range []float64{m.Score(Featurize("", "")), m.Score(Featurize("a", ""))} {
		if math.IsNaN(s) || math.IsInf(s, 0) {
			t.Fatalf("分数非有限：%v", s)
		}
	}
}

func indexOf(name string) int {
	for i, n := range Names {
		if n == name {
			return i
		}
	}
	return -1
}
