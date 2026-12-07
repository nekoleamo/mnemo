package store

import (
	"encoding/json"
	"time"
)

// 注入基线（meta.inject_baseline）：注入是**每轮都付**的成本（≈200 token / 800 B），
// 但它的质量长期只靠手感 —— 召回有 needles/复述/评委分，注入一个数都没有。
//
// 为什么放 meta 而不是 bench_results：bench_results 的列是 hit@1/3/8 + 延迟，专门服务
// "召回成绩"；注入的指标是会话命中 / 事实命中 / 字节利用率，塞进去要么造假列要么读错。
// meta 里存最近 N 次的 JSON 数组，够 doctor 报"现在多少、比上次好还是差"，不用改 schema。

// InjectRecord 一次注入基线快照。
type InjectRecord struct {
	Set        string `json:"set"`
	N          int    `json:"n"`              // 查询条数
	Runs       int    `json:"runs,omitempty"` // 取中位用了几次（>1 表示这只是中位，单条差异不该当信号）
	Tier       string `json:"tier,omitempty"` // 实际档位（base|pro）：两档数值差很远，趋势不能混着比
	SessionN   int    `json:"session_n"`      // 有期望会话的条数
	SessionHit int    `json:"session_hit"`    // 期望会话出现在注入块里的条数
	FactN      int    `json:"fact_n"`         // 带 expect_facts 的条数
	FactHit    int    `json:"fact_hit"`       // 至少命中一条事实的条数
	// 语义判官口径（2026-12-07，`--judge-cmd` 跑过才有）：
	// 字面口径量的是逐字子串，而注入块渲染的是改写摘要 —— 同一块字面 43% / 语义 71%，
	// 前者会把"模型其实读到了"记成漏。两个数都留：谁变了都能在趋势里看见。
	JudgeN       int     `json:"judge_n,omitempty"`       // 判官给了结论的条数（漏回的不计入分母）
	JudgeHit     int     `json:"judge_hit,omitempty"`     // 判官判 YES 的条数
	JudgeCmd     string  `json:"judge_cmd,omitempty"`     // 判官命令（截断）：换判官 = 换口径，别混着比
	JudgeSkipped int     `json:"judge_skipped,omitempty"` // 判官没回的条数（限流时会出现）：分母已扣掉它们
	AvgBytes     int     `json:"avg_bytes"`
	AvgItems     float64 `json:"avg_items"`
	Budget       int     `json:"budget,omitempty"` // 注入字节预算：800 与 1200 的命中数不是同一件事
	Empty        int     `json:"empty_blocks"`     // 空块或漏命中
	SessionsAt   int     `json:"sessions_at"`      // 跑的时候库里有几个会话
	CreatedAt    int64   `json:"created_at"`
}

const (
	metaInjectBaseline = "inject_baseline"
	injectKeep         = 30
)

// InjectKeep 历史保留条数（给命令层提示用）。
func InjectKeep() int { return injectKeep }

// SaveInjectRecord 追加一次注入基线（保留最近 injectKeep 次，旧的自动丢）。
//
// 保留少量历史而不是只留最新：注入的改动（卡摘要、笔记优先、字节裁剪）经常是
// "这个数上去、那个数下来"，没有前后对比根本判不出来。
func (d *DB) SaveInjectRecord(r InjectRecord) error {
	var all []InjectRecord
	if v, err := d.MetaGet(metaInjectBaseline); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &all) // 坏了就当空历史，不要因为历史坏了挡住本次落库
	}
	r.CreatedAt = time.Now().UnixMilli()
	all = append(all, r)
	if len(all) > injectKeep {
		all = all[len(all)-injectKeep:]
	}
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return d.MetaSet(metaInjectBaseline, string(b))
}

// InjectHistory 取注入基线历史（旧 → 新）。
func (d *DB) InjectHistory() ([]InjectRecord, error) {
	v, err := d.MetaGet(metaInjectBaseline)
	if err != nil || v == "" {
		return nil, err
	}
	var all []InjectRecord
	if err := json.Unmarshal([]byte(v), &all); err != nil {
		return nil, err
	}
	return all, nil
}
