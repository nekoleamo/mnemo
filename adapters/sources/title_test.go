package sources

import "testing"

// TestTitlePickerSkipsMachineShapes 首条 user turn 是机器形状时往后找自然语言，全无则回退旧行为。
//
// 三类样例逐字取自线上会话（2026-12-17 标题治理）：'}'、粘进来的 git diff、子代理模板头。
// 后一条自然行就是人真正说的第一句话；全被拦时保留旧行为（第一条），不能把标题变成空。
func TestTitlePickerSkipsMachineShapes(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"punct", []string{"}", "怎么把 mnemo 装到远程 Linux 机器？"}, "怎么把 mnemo 装到远程 Linux 机器？"},
		{"git diff", []string{"git diff a7d6c3b… -- cmd", "这一轮扫了 10 个旋钮，结论是什么"}, "这一轮扫了 10 个旋钮，结论是什么"},
		{"template", []string{"Task: 审查范围是 HEAD~1..HEAD", "帮我核对一下 v0.5.15 的发布说明"}, "帮我核对一下 v0.5.15 的发布说明"},
		{"all machine fallback", []string{"}", "Task: 审查范围是 HEAD"}, "}"},
		{"first natural wins", []string{"你好，先看一下回归", "git diff a..b"}, "你好，先看一下回归"},
		{"human request prefix", []string{"你是什么模型？", "好的"}, "你是什么模型？"},
		{"human please prefix", []string{"请把 X 迁到 Y", "继续"}, "请把 X 迁到 Y"},
	}
	for _, c := range cases {
		var p titlePicker
		for _, s := range c.in {
			p.Add(s)
		}
		if got := p.Title(); got != c.want {
			t.Errorf("%s: Title()=%q want %q", c.name, got, c.want)
		}
	}
}
