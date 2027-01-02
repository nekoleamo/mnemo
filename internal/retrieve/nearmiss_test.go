package retrieve

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestCollectNearMiss near-miss 通道：只收 minScore/预算裁剪的候选，只带 sid+score，cap 5 条/轮。
func TestCollectNearMiss(t *testing.T) {
	kept := []Hit{{SessionID: "kept-visible", Score: 0.08}}
	body := "- 标题 · p · kept-vis\n"
	hits := []Hit{
		{SessionID: "kept-visible", Score: 0.08},
		{SessionID: "kept-trimmed-0001", Score: 0.07}, // 进了 kept 但渲染里没有 = 预算裁剪
		{SessionID: "low-0001", Score: 0.015},         // 低于 minScore
		{SessionID: "low-0002", Score: 0.019},
		{SessionID: "high-not-kept", Score: 0.09}, // 不是 minScore/预算裁剪（如 weak/词法门）：不收
		{Tail: true, SessionID: "tail-0001", Score: 0.01},
	}
	keptAll := append(append([]Hit{}, kept...), Hit{SessionID: "kept-trimmed-0001", Score: 0.07})
	got := CollectNearMiss(hits, keptAll, body, 0.02, 5)
	var sids []string
	for _, n := range got {
		sids = append(sids, n.SID)
	}
	joined := strings.Join(sids, ",")
	if !strings.Contains(joined, "kept-trimmed-0001") || !strings.Contains(joined, "low-0001") || !strings.Contains(joined, "low-0002") {
		t.Fatalf("应收集预算裁剪与低于 minScore 的候选：%v", sids)
	}
	if strings.Contains(joined, "kept-visible") || strings.Contains(joined, "high-not-kept") || strings.Contains(joined, "tail-0001") {
		t.Fatalf("不该收可见命中/非裁剪候选/尾部文档：%v", sids)
	}
	// 脱敏：序列化后只允许 sid+score 两个字段
	for _, n := range got {
		b, _ := json.Marshal(n)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if len(m) != 2 {
			t.Fatalf("near-miss 只该带 sid+score：%s", b)
		}
	}
	// cap 5
	var many []Hit
	for i := 0; i < 10; i++ {
		many = append(many, Hit{SessionID: strings.Repeat("s", 3) + string(rune('a'+i)), Score: 0.01})
	}
	if got := CollectNearMiss(many, nil, "", 0.02, 5); len(got) != 5 {
		t.Fatalf("cap 应为 5：%d", len(got))
	}
}

// TestCollectNearMissRenderedEmpty kept 非空但 rendered 为空（预算极小把正文裁空）时，
// 全部 kept 候选都按被预算裁掉处理，不能因 rendered=="" 就整批丢掉近失信号。
func TestCollectNearMissRenderedEmpty(t *testing.T) {
	kept := []Hit{{SessionID: "kept-0001", Score: 0.08}, {SessionID: "kept-0002", Score: 0.07}}
	hits := append([]Hit{}, kept...)
	hits = append(hits, Hit{SessionID: "low-0003", Score: 0.01})
	got := CollectNearMiss(hits, kept, "", 0.02, 5)
	if len(got) != 3 {
		t.Fatalf("rendered 为空时 kept 应全部计入 near-miss（+低于 minScore）：%v", got)
	}
	if got[0].SID != "kept-0001" || got[1].SID != "kept-0002" || got[2].SID != "low-0003" {
		t.Fatalf("near-miss 应按分数降序：%v", got)
	}
}
