package retrieve

import (
	"context"
	"testing"
)

// 事实级核验的判据只有一个：facts 表里该会话有没有 state='active' 的行 ——
// 失效/被取代的行不算（否则「曾经有过结论」会被当成「现在有结论」）。
func TestFactVerifyModes(t *testing.T) {
	db := newDB(t)
	// invalid 事实挂在命中的 s0 上（不是命中集外的 s3）：否则 got["s3"] 永不存在，
	// 「invalid 不得打标」这条核心语义就是空跑（2026-12-29 审查）。
	if _, err := db.W().Exec(`INSERT INTO facts(project, subject, subject_raw, claim, state, session_id, event_ids, built_at, model)
		VALUES ('/tmp/p','沙箱','沙箱','沙箱执行用 tools/sandbox.sh','active','s1','',1,'m'),
		       ('/tmp/p','构建','构建','旧结论','invalid','s0','',1,'m')`); err != nil {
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
	if _, ok := got["s0"]; !ok {
		t.Fatalf("s0 应在命中集里（否则下面 invalid 不打标的断言是空跑）：%v", got)
	}
	if got["s0"] {
		t.Fatalf("s0 只有 invalid 事实，不该打标：%v", got)
	}
	if len(got) != 2 {
		t.Fatalf("命中集应恰好是 s0/s1 两个会话：%v", got)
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

	// 伪会话（note:）与尾挂文档不参与事实核验过滤：filter 下必须原样保留
	// （这条分支以前零覆盖，2026-12-29 审查）。
	kept := r.fillFactVerify([]Hit{
		{SessionID: "s1"},
		{SessionID: "note:42"},
		{SessionID: "doc:readme", Tail: true},
		{SessionID: "s0"},
	}, 0)
	var ids []string
	for _, h := range kept {
		ids = append(ids, h.SessionID)
	}
	if len(kept) != 3 || kept[0].SessionID != "s1" || kept[1].SessionID != "note:42" || kept[2].SessionID != "doc:readme" {
		t.Fatalf("filter 只应丢掉无事实支撑的真实会话 s0，伪会话/尾挂文档要留：%v", ids)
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

// TestFactVerifyHonorsAsOf as-of 召回下事实核验走双时间轴（FactsOfSessionsAt）：
// as-of 之后才成立的事实不算支撑，as-of 当时为真、后来 invalid 的仍算（2026-12-29 审计）。
func TestFactVerifyHonorsAsOf(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO facts(project, subject, subject_raw, claim, state, session_id, event_ids, built_at, model, valid_at, invalid_at)
		VALUES ('/tmp/p','a','a','c1','active','s1','',1,'m',2000,0),
		       ('/tmp/p','b','b','c2','invalid','s0','',1,'m',1000,3000)`); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	t.Setenv("MNEMO_FACT_VERIFY_MODE", "annotate")
	// as-of=1500：s1 的事实还没成立（valid_at=2000）；s0 的事实当时为真（1000~3000）
	hits := r.fillFactVerify([]Hit{{SessionID: "s1"}, {SessionID: "s0"}}, 1500)
	got := map[string]bool{}
	for _, h := range hits {
		got[h.SessionID] = h.HasActiveFact
	}
	if got["s1"] {
		t.Fatalf("as-of 1500 时 s1 的事实（valid_at=2000）还没成立，不该打标：%v", got)
	}
	if !got["s0"] {
		t.Fatalf("as-of 1500 时 s0 的事实仍为真（invalid_at=3000），应打标：%v", got)
	}
	// as-of=0（当下）：回到 state=active 口径 —— s1 true、s0 false
	hits = r.fillFactVerify([]Hit{{SessionID: "s1"}, {SessionID: "s0"}}, 0)
	for _, h := range hits {
		if h.SessionID == "s1" && !h.HasActiveFact {
			t.Fatalf("当下 s1 是 active，应打标：%+v", h)
		}
		if h.SessionID == "s0" && h.HasActiveFact {
			t.Fatalf("当下 s0 是 invalid，不该打标：%+v", h)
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

// TestFactVerifyQueryFailureKeepsHits 事实查询失败时原样退回命中集合：
// 核验是增强位不能拖垮召回 —— annotate 不打标但不丢命中，filter 也不能把真实会话全丢掉；
// non-as-of（ActiveFactsOfSessions）与 as-of（FactsOfSessionsAt）两条路径都验。
func TestFactVerifyQueryFailureKeepsHits(t *testing.T) {
	db := newDB(t)
	r := New(db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	hits := []Hit{{SessionID: "s1"}, {SessionID: "s2"}, {SessionID: "note:1"}}
	for _, mode := range []string{"annotate", "filter"} {
		for _, asOf := range []int64{0, 1000} {
			t.Setenv("MNEMO_FACT_VERIFY_MODE", mode)
			got := r.fillFactVerify(append([]Hit(nil), hits...), asOf)
			if len(got) != len(hits) {
				t.Fatalf("%s/asOf=%d: 查询失败应原样退回命中（%d → %d）", mode, asOf, len(hits), len(got))
			}
			for _, h := range got {
				if h.HasActiveFact {
					t.Fatalf("%s/asOf=%d: 查询失败不该打 HasActiveFact：%+v", mode, asOf, h)
				}
			}
		}
	}
}
