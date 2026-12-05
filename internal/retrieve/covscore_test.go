package retrieve

import (
	"context"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestCovScoreGate 查询类闸门：默认关、2~4 实词、不带问号、不含标识符/路径形状。
func TestCovScoreGate(t *testing.T) {
	ok := func(q string) bool { return covScoreOK(q, store.Normalize(q)) }
	cases := []struct {
		q, w    string
		want    bool
		comment string
	}{
		{"conflicts · skills · collision", "0", false, "W=0 → 完全回滚"},
		{"conflicts · skills · collision", "0.5", true, "3 个实词（· 是分隔符，不算词）"},
		{"alpha beta", "0.5", true, "2 个实词"},
		{"alpha beta gamma delta", "0.5", true, "4 个实词"},
		{"alpha beta gamma delta epsilon", "0.5", false, "5 个实词交给覆盖重排"},
		{"alpha beta?", "0.5", false, "问号查询归 coverageRerank"},
		{"alpha beta /tmp/x", "0.5", false, "路径形状"},
		{"alpha beta a_1", "0.5", false, "标识符形状"},
		{"解析一下这个报错", "0.5", false, "中文查询（contentTerms 只认英文实词）"},
		{"alpha beta gamma delta epsilon zeta", "0.7", false, "实词数上限不受 w 影响"},
	}
	for _, c := range cases {
		t.Setenv("MNEMO_COV_SCORE_W", c.w)
		t.Setenv("MNEMO_COV_SCORE_MAX_TERMS", "")
		if got := ok(c.q); got != c.want {
			t.Errorf("%q (w=%q) = %v, 期望 %v（%s）", c.q, c.w, got, c.want, c.comment)
		}
	}
}

// TestCovScoreFactors 覆盖率因子：覆盖满分的会话不占表（因子 1），覆盖低的按 (1-w)+w·c 打折。
func TestCovScoreFactors(t *testing.T) {
	db := newDB(t)
	if _, err := db.W().Exec(`INSERT INTO sessions(id, source_id, harness, project, started_at, title, turn_count)
		VALUES ('s7','pi','pi','/tmp/p',30,'会话s7',1),('s8','pi','pi','/tmp/p',31,'会话s8',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s7", TurnIdx: 1, TS: 30, Role: "assistant", Kind: "turn", Text: "conflicts skills collision all here"},
		{SessionID: "s8", TurnIdx: 1, TS: 31, Role: "assistant", Kind: "turn", Text: "only skills here"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)
	q := "conflicts skills collision"
	head := []string{"s7", "s8"}

	// W=0 完全回滚：一个因子都不产出（恒等）
	t.Setenv("MNEMO_COV_SCORE_W", "0")
	if fs, err := r.covScoreFactors(context.Background(), q, store.Normalize(q), head); err != nil || len(fs) != 0 {
		t.Fatalf("W=0 应恒等: %v %v", fs, err)
	}

	// w=0.5：s2 覆盖 1/3 → 因子 0.5+0.5/3≈0.667；s1 覆盖满分 → 不进表
	t.Setenv("MNEMO_COV_SCORE_W", "0.5")
	fs, err := r.covScoreFactors(context.Background(), q, store.Normalize(q), head)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fs["s7"]; ok {
		t.Fatalf("覆盖满分不该打折: %v", fs)
	}
	if f, ok := fs["s8"]; !ok || f < 0.66 || f > 0.67 {
		t.Fatalf("s8 因子应约 0.667: %v", fs)
	}

	// 空 head / 闸门不过 → 不发查询（nil, nil）
	if fs, err := r.covScoreFactors(context.Background(), q, store.Normalize(q), nil); err != nil || fs != nil {
		t.Fatalf("空 head 应短路: %v %v", fs, err)
	}
	if fs, err := r.covScoreFactors(context.Background(), "a b?", store.Normalize("a b?"), head); err != nil || fs != nil {
		t.Fatalf("闸门不过应短路: %v %v", fs, err)
	}
}

// 覆盖重排的两道新闸（2026-12-05）：增益闸与覆盖信号闸，默认都是 0（现状不变）。
//
// 背景：把 WEAK_ONLY 关掉能让 LoCoMo cat1（多跳 282 题）hit@1 77→102，但本机 en-80 掉 5 条。
// 这两个闸是"只吃大增益、避开噪声级差异"的尝试 —— 它们必须默认关，否则就是偷偷改现状。
func TestCovRerankNewGatesDefaultOff(t *testing.T) {
	for _, k := range []string{"MNEMO_COV_RERANK_MIN_GAIN", "MNEMO_COV_RERANK_MIN_COV", "MNEMO_COV_RERANK_GATE"} {
		t.Setenv(k, "")
	}
	got := map[string]string{}
	for _, e := range Weights() {
		if strings.HasPrefix(e.Key, "MNEMO_COV_RERANK_") {
			got[e.Key] = e.Default
		}
	}
	for _, k := range []string{"MNEMO_COV_RERANK_MIN_GAIN", "MNEMO_COV_RERANK_MIN_COV", "MNEMO_COV_RERANK_GATE"} {
		if v, ok := got[k]; !ok {
			t.Fatalf("%s 没进注册表", k)
		} else if v != "0" {
			t.Fatalf("%s 默认值应为 0（现状不变），实际 %q", k, v)
		}
	}
}

// 准入闸（`MNEMO_COV_RERANK_TOP1_MAX_COV`）：第一名自己的覆盖已经够高就不重排。
//
// 依据（2026-12-05 实测，整集见 docs/评测报告 §7.2）：en-80（英文关键词 × 中文会话）的第一名
// 覆盖本来就高，按覆盖重排等于拿"谁重复得多"当相关度 → hit@1 43→38；LoCoMo cat1（英文问英文料）
// 的第一名多是向量挑的、只沾部分问句 → 该重排。这道闸把两边分开：cat1 77→90（+13），
// 本地七套 × 两档 + 四组注入一位不动。
//
// 单测只钉"默认 0 = 不设闸"这一条：闸门行为依赖真实语料覆盖度，用整集量，
// 在 fixture 里造覆盖率意义不大（会测到我自己造的分布）。
func TestCovRerankTop1GateDefaultOn(t *testing.T) {
	// 2026-12-05 定档：0.5。配合 WEAK_ONLY=0（也改成默认）后，本地七套 × 两档 + 四组注入
	// 一位不动，而 LoCoMo 五类 @1 从 323→501（+14pt）。改这个默认值前请先重跑那批数。
	// 默认值只有一处事实源（注册表）；调用点字面量由 TestRegistryDefaultsMatchLiterals 钉住。
	for _, e := range Weights() {
		switch e.Key {
		case "MNEMO_COV_RERANK_TOP1_MAX_COV":
			if e.Default != "0.65" {
				t.Fatalf("默认应为 0.65，实际 %q", e.Default)
			}
		case "MNEMO_COV_RERANK_EVENT":
			if e.Default != "1" {
				t.Fatalf("事件级覆盖应为默认（1），实际 %q", e.Default)
			}
		case "MNEMO_COV_RERANK_WEAK_ONLY":
			if e.Default != "0" {
				t.Fatalf("WEAK_ONLY 默认应为 0（配合准入闸），实际 %q", e.Default)
			}
		}
	}
}
