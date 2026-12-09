package main

import (
	"strings"
	"testing"
	"time"
)

// TestBenchScoreStaleHintPerKind 过期提示给的重跑命令必须与集种类同源。
//
// 2026-12-09 审查：doc 集已进 benchScores（isTotalKind 认 kind='doc'），但 Stale() 两条提示
// 都无差别用 benchEvalHint()（`bench eval --set …`）—— 文档集用会话读取器跑只会得到 0 条并
// exit 0，那正是 benchkind.go 里写明要避免的"静默空成绩"。
// 同日第二轮审查：判 gap 的档也不能用 SessionsAt —— 文档集的语料是文档索引（文件/段），
// 会话涨过阈值就会给 doc 集报一个理由不成立的"过期"。
func TestBenchScoreStaleHintPerKind(t *testing.T) {
	now := int64(1_800_000_000_000)
	hourAgo := now - int64(time.Hour/time.Millisecond)

	session := benchScore{Set: "needles-950.jsonl", SessionsAt: 1000, CreatedAt: hourAgo}
	session.Tot.Kind = "合计"
	doc := benchScore{Set: "doc-30.jsonl", SessionsAt: 1000, CreatedAt: hourAgo}
	doc.Tot.Kind = benchSetDoc

	// ① 会话集：语料涨一倍该判 gap，重跑命令给 bench eval
	level, note := session.Stale(2000, 0.1, 24*time.Hour, now)
	if level != "gap" {
		t.Fatalf("会话集：语料涨一倍该判 gap，拿到 %q（%s）", level, note)
	}
	if !strings.Contains(note, "bench eval") {
		t.Fatalf("会话集：过期提示该给 bench eval，实际：%s", note)
	}

	// ② 文档集：会话数涨了**不算**语料变了（语料是文档索引，与会话数无关），
	//    既不判 gap，也不该建议用会话读取器（`bench eval` 只会拿到 0 条并 exit 0）。
	if lvl, n := doc.Stale(2000, 0.1, 24*time.Hour, now); lvl == "gap" || strings.Contains(n, "bench eval") {
		t.Fatalf("文档集被会话数判成过期（%q）：%s", lvl, n)
	}

	// ③ 太旧（age 档）同样按种类分派，且文档集提示里要点名索引脏的修法
	level, note = doc.Stale(1000, 0.1, time.Hour, now+2*int64(time.Hour/time.Millisecond))
	if level != "age" {
		t.Fatalf("超时该判 age，拿到 %q（%s）", level, note)
	}
	if !strings.Contains(note, "bench doc") || !strings.Contains(note, "doc index") {
		t.Fatalf("文档集过期提示既要说清怎么重跑、也要点名索引：%s", note)
	}
	if strings.Contains(note, "bench eval") {
		t.Fatalf("文档集不该被建议用会话读取器：%s", note)
	}

	// ④ 没到期时不该提任何命令
	if lvl, n := session.Stale(1000, 0.1, 24*time.Hour, now); lvl != "" || strings.Contains(n, "mnemo") {
		t.Fatalf("没到期不该给重跑命令：%q %s", lvl, n)
	}
}
