package digest

import (
	"github.com/nekoleamo/mnemo/internal/store"
)

// Sentence 一条候选结论句 + 它的来源事件 id。
//
// 带 id 是**为了让模型能交代出处**：卡片改写（`card build --writer llm`）的回写侧
// 逐句校验 `[事件id]` 是否真属于这个会话 —— 没有这条校验，模型就会"编一句很确定的话"，
// 而记忆系统最不能犯的错就是那个（见 cmd/mnemo/cardllm.go 的包内说明）。
type Sentence struct {
	EventID int64
	Text    string
}

// candidateTurns 往前看几条 assistant 回复（比建卡的 8 条多：改写要更多备选）。
const candidateTurns = 12

// candidateCap 一次给模型多少条候选句（素材体积与成本的主要变量）。
const candidateCap = 8

// candidatePerEvent 同一条事件最多贡献几句。
//
// 为什么需要：实测真库里最后一条 assistant 回复常常很长，切出 5~6 句，
// 于是素材里 8 条候选全来自同一个事件（同一个出处反复出现）——
// 既挤掉了更早轮次的候选，又让模型以为有 8 个独立依据。
const candidatePerEvent = 2

// CardCandidates 给卡片改写用的候选结论句（**只在离线两段式里调用**，不进运行时）。
//
// 与 conclusions 的分工：conclusions 决定"卡此刻写什么"，本函数只是把
// "可能成为结论的那些句子 + 出处"原样交给模型，让它在原文上做选择与压缩，
// 不自己新增事实。所以这里**不做打分**，只做"切句 + 去噪 + 按末尾优先排序"。
func CardCandidates(db *store.DB, sid string) ([]Sentence, error) {
	rows, err := db.R().Query(`SELECT id, CAST(substr(CAST(text AS BLOB),1,2000) AS TEXT) FROM events
		WHERE session_id = ?1 AND role = 'assistant' AND kind = 'turn' AND length(text) > 8
		ORDER BY turn_idx DESC LIMIT ?2`, sid, candidateTurns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Sentence
	seen := map[string]struct{}{}
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return nil, err
		}
		perEvent := 0
		for _, s := range sentences(text) {
			if perEvent >= candidatePerEvent {
				break
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, Sentence{EventID: id, Text: s})
			perEvent++
			if len(out) >= candidateCap {
				return out, rows.Err()
			}
		}
	}
	// rows 已按 turn_idx DESC 取；同一轮里保持句子出现顺序（叙述顺序）
	return out, rows.Err()
}
