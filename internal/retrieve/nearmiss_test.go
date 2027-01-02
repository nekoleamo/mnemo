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

// TestShortSIDMatchesRenderShortSession 口径钉死：shortSID 必须与渲染侧 cmd/mnemo 的
// shortSession 逐字一致（截前 8 字节、伪会话 id 带冒号也截、剔控制字符）。
// 用例向量与 cmd/mnemo/inject_test.go 的 TestShortSessionStripsControlChars 同步。
func TestShortSIDMatchesRenderShortSession(t *testing.T) {
	cases := map[string]string{
		"01cli000abcdef":   "01cli000",
		"note:1234567":     "note:123", // 伪会话 id 带冒号同样截前 8 字节
		"note:123":         "note:123",
		"01cli\x00\x1b0":   "01cli0",
		"01cli\n000":       "01cli000",
		"01 cli000":        "01cli000",
		"01·cli000":        "01cli000",
		"01：cli000":        "01cli000",
		"01\u202ecli000":   "01cli000",
		"\xff\xfeab12":     "\ufffd\ufffdab",
		"中文会话abc":          "中文", // 按 UTF-8 边界截到 ≤8 字节，不切半个字符
		"short":            "short",
		"cur-session-0001": "cur-sess",
	}
	for in, want := range cases {
		if got := shortSID(in); got != want {
			t.Fatalf("shortSID(%q)=%q，渲染侧同输入应为 %q", in, got, want)
		}
	}
}

// TestCollectNearMissPseudoSIDRendered 伪会话 id（笔记/页/文档）进 kept 且在渲染文本里
// 以短形态出现时，不能再被误判成「被预算裁掉」；控制字符形态同理。
func TestCollectNearMissPseudoSIDRendered(t *testing.T) {
	kept := []Hit{
		{SessionID: "note:1234567", Score: 0.08},
		{SessionID: "page:9876543", Score: 0.07},
		{SessionID: "01cli\n000abc", Score: 0.06},
	}
	body := "- 结论一 · p · note:123\n- 页标题 · p · page:987\n- 会话 · p · 01cli000\n"
	got := CollectNearMiss(append([]Hit{}, kept...), kept, body, 0.02, 5)
	if len(got) != 0 {
		t.Fatalf("已在渲染文本里出现短形态的 kept 不该记 near-miss：%v", got)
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

// TestCollectNearMissShortIDPrefixCollision 短 id 是另一条更长短 id 的前缀时，
// 不能因子串命中就误判成已渲染。
func TestCollectNearMissShortIDPrefixCollision(t *testing.T) {
	kept := []Hit{
		{SessionID: "short", Score: 0.08},      // 短 id "short"
		{SessionID: "short-0001", Score: 0.07}, // 短 id "short-00"，渲染里只有它
	}
	body := "- 标题 · p · short-00\n"
	got := CollectNearMiss(append([]Hit{}, kept...), kept, body, 0.02, 5)
	if len(got) != 1 || got[0].SID != "short" {
		t.Fatalf("前缀碰撞：只有 short 该判成被预算裁掉，实际 %v", got)
	}
}

// TestCollectNearMissSharedPrefixCollision 两条 kept 共享同一 8 字节前缀、只渲染一条时，
// 渲染出现过一次只能算一条已渲染，另一条仍要记 near-miss。
func TestCollectNearMissSharedPrefixCollision(t *testing.T) {
	kept := []Hit{
		{SessionID: "abcdefgh1111", Score: 0.08},
		{SessionID: "abcdefgh2222", Score: 0.07},
	}
	body := "- 标题 · p · abcdefgh：摘要\n"
	got := CollectNearMiss(append([]Hit{}, kept...), kept, body, 0.02, 5)
	if len(got) != 1 || got[0].SID != "abcdefgh2222" {
		t.Fatalf("同前缀只渲染一条时另一条应记 near-miss，实际 %v", got)
	}
}

// TestCollectNearMissShortIDBoundaries 短 id 后跟 `：` / `(待核)` / 行尾都算已渲染，
// 但嵌在更长 token 里（无字段边界）不算。
func TestCollectNearMissShortIDBoundaries(t *testing.T) {
	kept := []Hit{
		{SessionID: "sess-a0123", Score: 0.08},
		{SessionID: "note:1234567", Score: 0.07},
		{SessionID: "sess-b02123", Score: 0.06},
	}
	body := "- 标题 · p · sess-a01：摘要\n- 结论 · p · note:123(待核)\n- 别条 · p · xsess-b020\n"
	got := CollectNearMiss(append([]Hit{}, kept...), kept, body, 0.02, 5)
	if len(got) != 1 || got[0].SID != "sess-b02123" {
		t.Fatalf("只有嵌在更长 token 里的 sess-b02123 该判被裁，实际 %v", got)
	}
}
