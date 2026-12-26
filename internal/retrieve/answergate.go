package retrieve

import "fmt"

// 答案存在性自检（P0，2026-12-26）：只给注入块做诊断，**绝不**当自动触发/闸门用。
//
// 为什么要这个定位（docs/方法-评测与调参.md §一）：模型判「够不够回答」测的是
// 「注入块里有没有答案」，不是「库里有没有」—— 拿它当闸门会误杀一半真命中（14/18），
// 而且远端延迟 p95 5.6 s。所以这里做一个**零模型的确定性自检**：
//
//	pass  ⇐ 非尾部命中里有一条被 active 事实撑着（HasActiveFact，或）
//	         有一条 Confidence ≥ MNEMO_ANSWER_GATE_CONF
//	weak  ⇐ 都没有（块大概率答不了：该补召回/加预算，而不是丢结果）
//
// 开启方式（`MNEMO_ANSWER_GATE=1`，默认 0 关）只影响观测面：
//   - `inject --json` 多一个 answer_gate 字段；
//   - 文本注入路径不变（stderr 一行诊断，stdout 一字不动）。
func AnswerGateEnabled() bool { return envInt("MNEMO_ANSWER_GATE", 0) == 1 }

// AnswerGateThreshold 自检用的置信度阈值（默认 0.8；只在闸门开启时有意义）。
func AnswerGateThreshold() float64 { return envFloat("MNEMO_ANSWER_GATE_CONF", 0.8) }

// AnswerGateCheck 对（已经筛过的）注入候选做自检。
// 返回的字符串：`pass:fact` / `pass:conf=0.91` / `weak:conf=0.31` / `weak:empty`。
func AnswerGateCheck(hits []Hit) (bool, string) {
	conf := AnswerGateThreshold()
	has := false
	fact := false
	best := 0.0
	for _, h := range hits {
		if h.Tail {
			continue
		}
		has = true
		if h.HasActiveFact {
			fact = true
		}
		if h.Confidence > best {
			best = h.Confidence
		}
	}
	if !has {
		return false, "weak:empty"
	}
	if fact {
		return true, "pass:fact"
	}
	if best >= conf {
		return true, fmt.Sprintf("pass:conf=%.2f", best)
	}
	return false, fmt.Sprintf("weak:conf=%.2f", best)
}

// AnswerGateVerdict 给 inject 用的包装：关着时返回空串（JSON 里 omitted）。
func AnswerGateVerdict(hits []Hit) string {
	if !AnswerGateEnabled() {
		return ""
	}
	_, reason := AnswerGateCheck(hits)
	return reason
}
