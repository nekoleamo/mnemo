package rank

import (
	"strings"
	"testing"
)

// TestPromptShape prompt 的三条硬约束：编号从 1 开始、一行一条、只输出编号。
//
// 这三条都不是审美：编号决定解析（0 基/1 基猜错就整体错位）、一行一条决定模型数得清、
// "只输出编号"决定可解析率。§43 里 title-only 之所以能用，就是 prompt 小到没有解释空间。
func TestPromptShape(t *testing.T) {
	cands := []Cand{
		{SID: "a", Title: "  清理下载缓存  "},
		{SID: "b", Title: ""},
		{SID: "c", Title: strings.Repeat("很长", 80)},
	}
	p := Prompt("清理缓存", cands)
	if strings.Contains(p, "0.") {
		t.Fatalf("编号应从 1 开始：\n%s", p)
	}
	for _, want := range []string{"问题：清理缓存", "1. 清理下载缓存", "2. (无标题)", "只输出编号"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt 缺 %q：\n%s", want, p)
		}
	}
	// 标题超 80 字要截断（prompt 越小，模型的无效推理越少）
	if strings.Contains(p, strings.Repeat("很长", 60)) {
		t.Fatal("长标题应被截断")
	}
}

// TestParseOrder 模型输出各种形状都要能解析，越界/重复要丢掉。
func TestParseOrder(t *testing.T) {
	cases := map[string][]int{
		"3,1,2":        {2, 0, 1},
		"3，1，2":        {2, 0, 1},
		"1. 3\n2. 1\n": {0, 2, 1}, // 行首序号也会被当成编号 → prompt 才要求"只输出一行编号"
		"2 1 3":        {1, 0, 2},
		"1,1,2":        {0, 1},
		"9,1":          {0}, // 9 越界丢弃
		"":             nil,
		"没有编号":         nil,
		"10,2,1":       {1, 0},
	}
	for raw, want := range cases {
		got := ParseOrder(raw, 3)
		if len(got) != len(want) {
			t.Fatalf("%q → %v，期望 %v", raw, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%q → %v，期望 %v", raw, got, want)
			}
		}
	}
}

// TestReorderKeepsMissing 模型漏掉的候选要补在后面（否则 hit@8 会凭空变小）。
func TestReorderKeepsMissing(t *testing.T) {
	cands := []Cand{{SID: "a"}, {SID: "b"}, {SID: "c"}, {SID: "d"}}
	got := Reorder(cands, []int{2, 0})
	var sids []string
	for _, c := range got {
		sids = append(sids, c.SID)
	}
	want := "c,a,b,d"
	if strings.Join(sids, ",") != want {
		t.Fatalf("重排结果 %s，期望 %s", strings.Join(sids, ","), want)
	}
	// 长度不变是最重要的不变量
	if len(got) != len(cands) {
		t.Fatalf("重排不该丢候选：%d → %d", len(cands), len(got))
	}
	// 原切片不能被改（调用方还要按原序算基线）
	if cands[0].SID != "a" {
		t.Fatal("Reorder 不该原地改输入切片")
	}
}

// TestScorePrefix 真值是 8 位短 id，库里是 36 位 uuid → 必须按前缀比。
func TestScorePrefix(t *testing.T) {
	ordered := []Cand{{SID: "aaaa1111-2222"}, {SID: "bbbb3333-4444"}}
	if !Score(ordered, "bbbb3333", 2) {
		t.Fatal("hit@2 应命中 bbbb3333")
	}
	if Score(ordered, "bbbb3333", 1) {
		t.Fatal("hit@1 不该命中")
	}
	if Score(ordered, "cccc", 2) {
		t.Fatal("不存在的会话不该命中")
	}
}
