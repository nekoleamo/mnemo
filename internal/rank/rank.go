// Package rank 会话级 listwise 重排的**纯逻辑**（拼 prompt、解析模型输出、按序重排）。
//
// 为什么单独一层：重排的成败 90% 在 prompt 与解析，而那两部分完全不需要模型就能测。
// 真正调模型的那一手（外部批处理命令）留在 cmd 层，与 note refine 同一套（mnemo 自己
// 永不发请求 —— 这是"base 零模型"承诺的一部分）。
//
// 依据（docs/bench-tuning.md §43）：同样是 top-20 候选，
//
//	标题+300 字工具切片   hit@1 45 · prompt ≈6 KB
//	title-only            hit@1 46 · prompt 1188 字
//
// 所以这里**只用标题**：工具切片是段落噪声，而 listwise 判的是"哪条会话在回答这个问题"。
package rank

import (
	"fmt"
	"strings"
)

// Cand 一条候选会话（重排只需要会话级摘要）。
type Cand struct {
	SID   string
	Title string
}

// Prompt 拼 listwise 重排的 payload。
//
// 三条约束（每条都来自实测）：
//  1. 编号从 1 开始、一行一条 —— 模型输出 "3,1,2" 时不用猜它是 0 基还是 1 基；
//  2. 明确"只输出编号"：多一句解释就得多解析一类格式；
//  3. 空标题的候选不丢，写占位符 —— 丢候选会让"重排前后 hit@8 不一致"，评测时看不出是重排的锅。
func Prompt(q string, cands []Cand) string {
	var b strings.Builder
	b.WriteString("下面是一个用户问题，和若干条候选记忆（编号 + 标题）。按「哪条会话在回答这个问题」排序。\n")
	b.WriteString("只输出编号，从最相关到最不相关，逗号分隔，不要解释。\n\n")
	b.WriteString("问题：")
	b.WriteString(strings.TrimSpace(q))
	b.WriteString("\n\n候选：\n")
	for i, c := range cands {
		t := oneLine(c.Title)
		if t == "" {
			t = "(无标题)"
		}
		if len([]rune(t)) > 80 {
			t = string([]rune(t)[:80])
		}
		fmt.Fprintf(&b, "%d. %s\n", i+1, t)
	}
	b.WriteString("\n只输出编号：")
	return b.String()
}

// ParseOrder 解析模型输出 → 0 基下标序列。
//
// 容错到"能救就救"：中英文逗号/顿号/空格/换行/句号都当分隔符，`3.` 这种带点的也认；
// 越界与重复直接跳过（模型偶尔会把编号数错）。返回的顺序一定只含合法下标，
// 但**可能不完整** —— 调用方负责把没出现的候选按原序追加在后面（否则重排会"丢候选"）。
func ParseOrder(raw string, n int) []int {
	var out []int
	seen := make([]bool, n)
	num := 0
	flush := func() {
		if num >= 1 && num <= n && !seen[num-1] {
			seen[num-1] = true
			out = append(out, num-1)
		}
		num = 0
	}
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			num = num*10 + int(r-'0')
			continue
		}
		flush()
	}
	flush()
	return out
}

// Reorder 按模型给的顺序重排；模型漏掉的候选按原序补在后面。
//
// 为什么补而不是丢：丢候选会让"重排后 hit@8 变小"变成一个假象（其实是候选没了）。
// 补在后面既保住 hit@8，也让漏排的代价只落在 hit@1 上 —— 这是评测能解释的形状。
func Reorder(cands []Cand, order []int) []Cand {
	out := make([]Cand, 0, len(cands))
	used := make([]bool, len(cands))
	for _, i := range order {
		if i < 0 || i >= len(cands) || used[i] {
			continue
		}
		used[i] = true
		out = append(out, cands[i])
	}
	for i := range cands {
		if !used[i] {
			out = append(out, cands[i])
		}
	}
	return out
}

// Score 评测用：按重排后的次序算 hit@k（expect 是期望会话 id 的前缀）。
//
// 前缀比较而不是全等：评测集的真值是 8 位短 id（人看的形式），库里是 36 位 uuid。
func Score(ordered []Cand, expectPrefix string, k int) bool {
	if k > len(ordered) {
		k = len(ordered)
	}
	for _, c := range ordered[:k] {
		if strings.HasPrefix(c.SID, expectPrefix) {
			return true
		}
	}
	return false
}

// TopK 只留前 k 条候选（重排前先截断：20 条是实测的甜点，见 §43）。
func TopK(cands []Cand, k int) []Cand {
	if k <= 0 || len(cands) <= k {
		return cands
	}
	return cands[:k]
}

// oneLine 压成一行。
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
