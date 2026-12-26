package retrieve

import (
	"context"
	"testing"
)

// 事实级核验的判据只有一个：facts 表里该会话有没有 state='active' 的行 ——
// 失效/被取代的行不算（否则「曾经有过结论」会被当成「现在有结论」）。
func TestFactVerifyModes(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO facts(project, subject, subject_raw, claim, state, session_id, event_ids, built_at, model)
		VALUES ('/tmp/p','沙箱','沙箱','沙箱执行用 tools/sandbox.sh','active','s1','',1,'m'),
		       ('/tmp/p','构建','构建','旧结论','invalid','s3','',1,'m')`); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	ctx := context.Background()

	// 默认 off：不打标、不丢命中（行为与历史完全一致，零额外 SQL）。
	t.Setenv("MNEMO_FACT_VERIFY_MODE", "")
	hits, _, err := r.Recall(ctx, "沙箱", Options{Limit: 5, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) < 2 {
		t.Fatalf("off 模式不该丢命中，拿到 %d 条", len(hits))
	}
	for _, h := range hits {
		if h.HasActiveFact {
			t.Fatalf("off 模式不该打 HasActiveFact：%+v", h)
		}
	}

	// annotate：只打标不丢命中；active 事实的 s1 为 true，invalid 事实的 s3 仍 false。
	t.Setenv("MNEMO_FACT_VERIFY_MODE", "annotate")
	hits, _, err = r.Recall(ctx, "沙箱", Options{Limit: 5, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, h := range hits {
		got[h.SessionID] = h.HasActiveFact
	}
	if len(got) < 2 {
		t.Fatalf("annotate 模式不该丢命中，拿到 %v", got)
	}
	if !got["s1"] {
		t.Fatalf("s1 有 active 事实，应打标：%v", got)
	}
	if got["s0"] {
		t.Fatalf("s0 没有事实，不该打标：%v", got)
	}
	if v, ok := got["s3"]; ok && v {
		t.Fatalf("s3 只有 invalid 事实，不该打标：%v", got)
	}

	// filter：丢掉没有 active 事实支撑的会话命中，s1 留下。
	t.Setenv("MNEMO_FACT_VERIFY_MODE", "filter")
	hits, st, err := r.Recall(ctx, "沙箱", Options{Limit: 5, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatalf("filter 模式把有事实的 s1 也丢了（cands=%v）", st.Cands)
	}
	for _, h := range hits {
		if isPseudoID(h.SessionID) || h.Tail {
			continue
		}
		if !h.HasActiveFact {
			t.Fatalf("filter 模式留下了无 active 事实的命中：%+v", h)
		}
	}
	if st.Cands["fact_verify_dropped"] <= 0 {
		t.Fatalf("filter 丢掉的条数要记进 Stats.Cands：%v", st.Cands)
	}

	// 未知值按 off 处理（保守值优先，别让拼错的值默默变成 filter）。
	t.Setenv("MNEMO_FACT_VERIFY_MODE", "filtre")
	hits, _, err = r.Recall(ctx, "沙箱", Options{Limit: 5, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.HasActiveFact {
			t.Fatalf("非法模式值应按 off 处理：%+v", h)
		}
	}
}

func TestAnswerGateCheck(t *testing.T) {
	t.Setenv("MNEMO_ANSWER_GATE_CONF", "0.8")
	if AnswerGateEnabled() {
		t.Fatal("MNEMO_ANSWER_GATE 默认必须关闭")
	}
	t.Setenv("MNEMO_ANSWER_GATE", "1")
	if !AnswerGateEnabled() {
		t.Fatal("MNEMO_ANSWER_GATE=1 应开启")
	}

	cases := []struct {
		name  string
		hits  []Hit
		pass  bool
		reasn string
	}{
		{"空块", nil, false, "weak:empty"},
		{"只有尾部文档", []Hit{{SessionID: "doc:x", Tail: true, Confidence: 1}}, false, "weak:empty"},
		{"有 active 事实", []Hit{{SessionID: "s1", HasActiveFact: true, Confidence: 0.1}}, true, "pass:fact"},
		{"置信度过线", []Hit{{SessionID: "s1", Confidence: 0.85}}, true, "pass:conf=0.85"},
		{"置信度不够", []Hit{{SessionID: "s1", Confidence: 0.31}}, false, "weak:conf=0.31"},
	}
	for _, c := range cases {
		pass, reason := AnswerGateCheck(c.hits)
		if pass != c.pass || reason != c.reasn {
			t.Errorf("%s: got (%v,%q) want (%v,%q)", c.name, pass, reason, c.pass, c.reasn)
		}
	}

	// 关着时 verdict 必须是空串（JSON omitempty，不改变已有 schema）。
	t.Setenv("MNEMO_ANSWER_GATE", "0")
	if v := AnswerGateVerdict([]Hit{{SessionID: "s1", Confidence: 0.9}}); v != "" {
		t.Fatalf("闸门关闭时 verdict 必须为空，得到 %q", v)
	}
	// 阈值旋钮生效。
	t.Setenv("MNEMO_ANSWER_GATE", "1")
	t.Setenv("MNEMO_ANSWER_GATE_CONF", "0.9")
	if pass, _ := AnswerGateCheck([]Hit{{SessionID: "s1", Confidence: 0.85}}); pass {
		t.Fatal("阈值 0.9 时 0.85 不该过线")
	}
}
