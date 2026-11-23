package ranker

import (
	"math"
	"testing"
)

// TestTrainSeparable 可分的玩具数据：模型必须学出"该特征越大越相关"。
//
// 这条守的是训练循环本身（梯度方向、标准化、正样本加权）。学不出来的话，
// 后面在真语料上的任何结论都不可信。
func TestTrainSeparable(t *testing.T) {
	var samples []Sample
	for i := 0; i < 50; i++ {
		// 正样本：title_overlap = 1；负样本：0（其余特征相同）
		pos := Feature{SessionID: "p", LogScore: -3, LogMatches: 1, TitleOverlap: 1, LogEvents: 2}
		neg := Feature{SessionID: "n", LogScore: -3, LogMatches: 1, TitleOverlap: 0, LogEvents: 2}
		samples = append(samples, Sample{X: pos, Label: 1}, Sample{X: neg, Label: 0})
	}
	m := Train(samples, TrainOptions{})
	if len(m.Weights) != len(Names) {
		t.Fatalf("权重维度不对：%d", len(m.Weights))
	}
	idx := 0
	for i, n := range Names {
		if n == "title_overlap" {
			idx = i
		}
	}
	if m.Weights[idx] <= 0 {
		t.Fatalf("title_overlap 的权重应为正，得到 %v", m.Weights[idx])
	}
	// 排序：正样本必须排在前面
	ranked := m.Rank([]Feature{
		{SessionID: "n", LogScore: -3, LogMatches: 1, TitleOverlap: 0, LogEvents: 2},
		{SessionID: "p", LogScore: -3, LogMatches: 1, TitleOverlap: 1, LogEvents: 2},
	})
	if ranked[0].SessionID != "p" {
		t.Fatalf("正样本应排第一，得到 %s", ranked[0].SessionID)
	}
}

// TestTrainDeterministic 同一份数据两次训练权重必须一致（否则"这个配置有效"无法复现）。
func TestTrainDeterministic(t *testing.T) {
	samples := []Sample{
		{X: Feature{SessionID: "a", LogScore: -2.5, Cjk: 1, TitleOverlap: 0.5}, Label: 1},
		{X: Feature{SessionID: "b", LogScore: -3.1, Trgm: 1, LogMatches: 2}, Label: 0},
		{X: Feature{SessionID: "c", LogScore: -3.4, LogMatches: 1, Recency: 0.9}, Label: 1},
	}
	a := Train(samples, TrainOptions{Epochs: 50})
	b := Train(samples, TrainOptions{Epochs: 50})
	for i := range a.Weights {
		if math.Abs(a.Weights[i]-b.Weights[i]) > 1e-12 {
			t.Fatalf("第 %d 维权重不稳定：%v vs %v", i, a.Weights[i], b.Weights[i])
		}
	}
}

// TestScoreWithoutModel 空模型/维度不符时返回 0（调用方据此"当作没有重排"）。
func TestScoreWithoutModel(t *testing.T) {
	m := &Model{}
	if got := m.Score(Feature{SessionID: "x", LogScore: -1}); got != 0 {
		t.Fatalf("空模型应返回 0，得到 %v", got)
	}
}

// TestTitleOverlap 覆盖率口径：查询 token 有多少出现在标题里。
func TestTitleOverlap(t *testing.T) {
	if got := TitleOverlap(nil, []string{"a"}); got != 0 {
		t.Fatalf("空查询应为 0：%v", got)
	}
	if got := TitleOverlap([]string{"a", "b"}, []string{"a"}); got != 0.5 {
		t.Fatalf("半覆盖应为 0.5：%v", got)
	}
	if got := TitleOverlap([]string{"a"}, []string{"a", "b", "c"}); got != 1 {
		t.Fatalf("全覆盖应为 1（不按标题长度惩罚）：%v", got)
	}
}

// TestHasLane 前缀匹配：cjk_cnt 也算 cjk。
func TestHasLane(t *testing.T) {
	lanes := []string{"cjk_cnt", "trgm", "note"}
	if HasLane(lanes, "cjk") != 1 || HasLane(lanes, "trgm") != 1 || HasLane(lanes, "note") != 1 {
		t.Fatal("前缀匹配失败")
	}
	if HasLane(lanes, "fts") != 0 {
		t.Fatal("不该命中未出现的路")
	}
}
