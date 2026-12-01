package retrieve

import (
	"context"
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
