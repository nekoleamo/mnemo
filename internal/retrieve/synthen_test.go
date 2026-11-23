package retrieve

import (
	"context"
	"testing"
)

// TestEnglishKeywordLane 英文关键词通道（source='doc2query-en'）的三道门。
//
// 为什么要有这条通道：中文记忆 + 英文提问的跨语言召回，base 档（零模型）原本无解 ——
// 60 条英文复述查询只有 7/14/20。办法是给会话**预先索引英文关键词**（离线一次模型，
// 运行时只读，base 红线不破），复述集随即 7/14/20 → 31/48/56。
//
// 三道门缺一不可（每条都有实测依据，见 docs/bench-tuning.md §63）：
//
//	① 只服务英文查询 —— 中文查询吃这批英文词是纯噪声（needles 669→664、xling 67→65）；
//	② 精确标识符型查询不接 —— 答案是逐字命中，英文关键词会抢走名次；
//	③ pro 档不接 —— 向量路本身就是跨语言的且更强（pro 开 = 33/50/58，关 = 44/52/54）。
func TestEnglishKeywordLane(t *testing.T) {
	db := newDB(t)
	// 一条只有英文关键词、没有任何事件词面命中的"会话记忆"
	if _, err := db.W().Exec(`INSERT INTO session_queries(session_id, q, q_norm, q_bigram, source, model, created_at)
		VALUES ('s1','homebrew update slow','homebrew update slow','homebrew update slow','doc2query-en','test',1)`); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		tier  string
		query string
		want  bool
	}{
		{"英文问句 + base：走", "base", "how do I fix slow homebrew update", true},
		{"中文问句 + base：不走", "base", "构建脚本为什么总失败", false},
		{"精确标识符 + base：不走", "base", "homebrew:42 update", false},
		{"英文问句 + pro：不走（向量更强，关键词会抢名次）", "pro", "how do I fix slow homebrew update", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("MNEMO_TIER", c.tier)
			// 关掉其它通道，只留合成问（否则 s1 可能被别的路捞回来）
			t.Setenv("MNEMO_PRIOR_SYNTH", "0")
			t.Setenv("MNEMO_PRIOR_TEMPLATE", "0")
			t.Setenv("MNEMO_PRIOR_VECTOR", "0")
			t.Setenv("MNEMO_PRIOR_NOTE", "0")
			t.Setenv("MNEMO_PRIOR_PAGE", "0")
			t.Setenv("MNEMO_PRIOR_DOC", "0")
			_, st, err := New(db).Recall(context.Background(), c.query,
				Options{Limit: 5, Snippet: 60, Mode: "recall"})
			if err != nil {
				t.Fatal(err)
			}
			got := st.Cands["synth"] > 0
			if got != c.want {
				t.Fatalf("合成问通道命中=%v（want %v），cands=%v", got, c.want, st.Cands)
			}
		})
	}
}
