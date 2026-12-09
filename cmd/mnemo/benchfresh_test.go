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
func TestBenchScoreStaleHintPerKind(t *testing.T) {
	now := int64(1_800_000_000_000)
	hourAgo := now - int64(time.Hour/time.Millisecond)

	session := benchScore{Set: "needles-950.jsonl", SessionsAt: 1000, CreatedAt: hourAgo}
	session.Tot.Kind = "合计"
	doc := benchScore{Set: "doc-30.jsonl", SessionsAt: 1000, CreatedAt: hourAgo}
	doc.Tot.Kind = benchSetDoc

	// ① 语料变了（gap 档）：会话集给 bench eval，文档集给 bench doc
	for _, tc := range []struct {
		name string
		sc   benchScore
		want string
		bad  string
	}{
		{"会话集", session, "bench eval", "bench doc"},
		{"文档集", doc, "bench doc", "bench eval"},
	} {
		level, note := tc.sc.Stale(2000, 0.1, 24*time.Hour, now)
		if level != "gap" {
			t.Fatalf("%s：语料涨一倍该判 gap，拿到 %q（%s）", tc.name, level, note)
		}
		if !strings.Contains(note, tc.want) {
			t.Fatalf("%s：过期提示该给 %q，实际：%s", tc.name, tc.want, note)
		}
		// "bench doc" 里不含 "bench eval"，所以这条断言对文档集是有效的负例；
		// 会话集反过来要注意 "bench eval" 不能出现在文档集的提示里。
		if tc.sc.Tot.Kind == benchSetDoc && strings.Contains(note, tc.bad) {
			t.Fatalf("%s：提示里出现了错的读取器 %q：%s", tc.name, tc.bad, note)
		}
	}

	// ② 太旧（age 档）同样按种类分派，且文档集提示里要点名索引脏的修法
	level, note := doc.Stale(1000, 0.1, time.Hour, now+2*int64(time.Hour/time.Millisecond))
	if level != "age" {
		t.Fatalf("超时该判 age，拿到 %q（%s）", level, note)
	}
	if !strings.Contains(note, "bench doc") || !strings.Contains(note, "doc index") {
		t.Fatalf("文档集过期提示既要说清怎么重跑、也要点名索引：%s", note)
	}
	if strings.Contains(note, "bench eval") {
		t.Fatalf("文档集不该被建议用会话读取器：%s", note)
	}

	// ③ 没到期时不该提任何命令
	if lvl, n := session.Stale(1000, 0.1, 24*time.Hour, now); lvl != "" || strings.Contains(n, "mnemo") {
		t.Fatalf("没到期不该给重跑命令：%q %s", lvl, n)
	}
}
