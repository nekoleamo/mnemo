package retrieve

import (
	"context"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// TestCardLane 卡路：默认关（实测负收益），显式打开后能把"只有摘要里说得清"的会话捞回来。
//
// 为什么这条测试重要：卡路的默认值是被实测推翻过一次的（docs/bench-tuning.md §45）。
// 测试要同时钉住两件事：① 默认不开（否则 needles 掉 8 条）；② 打开时确实有作用
// （否则这段代码就是"看着有、其实没用"）。
func TestCardLane(t *testing.T) {
	db := newDB(t)
	// 给 s2 建一张"摘要里有、事件里没这些词"的卡
	if _, err := db.UpsertCard(store.Card{
		SessionID: "s2", Project: "/tmp/p", Title: "下载缓存清理",
		Digest:   "结论:清理越用越大的下载缓存要按 mtime 排 ; 文件: clean.go",
		Keywords: "下载缓存 clean.go",
	}); err != nil {
		t.Fatal(err)
	}
	r := New(db)

	// 默认关：这个查询的事件路本来没有候选，卡路不该补进来
	got, st, err := r.Recall(context.Background(), "清理越用越大的下载缓存", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Cands["card"]; ok {
		t.Fatalf("卡路默认应关闭，cands=%v", st.Cands)
	}
	for _, h := range got {
		if h.SessionID == "s2" {
			t.Fatalf("卡路关闭时不该由卡引入会话：%+v", h)
		}
	}

	// 显式打开：卡路出手，把 s2 带进候选
	t.Setenv("MNEMO_PRIOR_CARD", "0.5")
	r = New(db)
	got, st, err = r.Recall(context.Background(), "清理越用越大的下载缓存", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if st.Cands["card"] == 0 {
		t.Fatalf("打开卡路后应有候选，cands=%v", st.Cands)
	}
	found := false
	for _, h := range got {
		if h.SessionID == "s2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("卡路应把 s2 带进结果：%+v", got)
	}
}

// TestCardLaneSkipsWhenLexicalRich 词法候选充足时不跑卡路（同一条实测结论：
// 卡是整段摘要，跟精确词面命中抢名次只会掉分）。
func TestCardLaneSkipsWhenLexicalRich(t *testing.T) {
	db := newDB(t)
	if _, err := db.UpsertCard(store.Card{
		SessionID: "s0", Title: "沙箱里跑构建脚本总失败", Digest: "结论:沙箱里跑构建脚本总失败",
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MNEMO_PRIOR_CARD", "0.5")
	r := New(db)
	_, st, err := r.Recall(context.Background(), "沙箱", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Cands["card"]; ok {
		t.Fatalf("词法路候选充足时不该跑卡路：%v", st.Cands)
	}
}
