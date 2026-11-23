package retrieve

import (
	"context"
	"strings"
	"testing"

	"github.com/nekoleamo/mnemo/internal/store"
)

// oneHopFixture 造一对"同源证据"的会话：s0 词法强命中，s2 弱命中且笔记与 s0 的笔记相连。
//
// 为什么 s2 也要有事件：1-hop 只**加成**已经进候选的会话（不引入新会话，见 onehop.go），
// 而种子（排名前 N）自己是排除的 —— 所以测试里把 MNEMO_ONEHOP_TOP 压到 1：
// 只有 s0 当种子，s2 才是"被传到的那个"。
func oneHopFixture(t *testing.T) *store.DB {
	t.Helper()
	db := newDB(t)
	if _, err := db.InsertEvents([]store.EventRow{
		{SessionID: "s2", TurnIdx: 2, TS: 100, Role: "assistant", Kind: "turn",
			Text: strings.Repeat("先聊了一堆无关的进展和排期。", 20) + "最后顺口提一句沙箱的事"},
	}); err != nil {
		t.Fatal(err)
	}
	n0, err := db.AddNote(store.Note{Project: "/tmp/p", Kind: "decision", State: "accepted",
		Text: "沙箱构建一律走 go build，别用 pnpm build", SourceSession: "s0"})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := db.AddNote(store.Note{Project: "/tmp/p", Kind: "decision", State: "accepted",
		Text: "沙箱构建要用 go build 的原因是 pnpm 会写宿主目录", SourceSession: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W().Exec(`INSERT INTO note_links(src, dst, kind, weight, built_at) VALUES (?1,?2,'related',0.9,1)`, n0, n2); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestOneHopBoost 开关打开时，与命中会话"同源"的会话拿到加成；关着时一分都不动。
func TestOneHopBoost(t *testing.T) {
	db := oneHopFixture(t)
	r := New(db)
	base, st0, err := r.Recall(context.Background(), "沙箱", Options{Limit: 5, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st0.Cands["onehop"]; ok {
		t.Fatalf("默认（MNEMO_ONEHOP=0）不该跑传播：%v", st0.Cands)
	}
	t.Setenv("MNEMO_ONEHOP", "2")
	t.Setenv("MNEMO_ONEHOP_TOP", "1")
	on, st1, err := r.Recall(context.Background(), "沙箱", Options{Limit: 5, Snippet: 40})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st1.Cands["onehop"]; !ok {
		t.Fatalf("打开后应该有 onehop 候选：%v", st1.Cands)
	}
	score := func(hits []Hit) map[string]float64 {
		m := map[string]float64{}
		for _, h := range hits {
			m[h.SessionID] = h.Score
		}
		return m
	}
	b, o := score(base), score(on)
	// 被传播的会话分数必须变高（s1 是 s0 的邻居）
	grew := false
	for sid, s := range o {
		if s > b[sid]+1e-9 {
			grew = true
		}
	}
	if !grew {
		t.Fatalf("传播后应有会话分数上升：before=%v after=%v", b, o)
	}
	// lane 里要能看到 onehop，否则"到底谁把这条捞回来的"看不出来
	for _, h := range on {
		if strings.Contains(strings.Join(h.Lanes, ","), "onehop") {
			return
		}
	}
	t.Fatalf("被传播的命中应记 onehop lane：%+v", on)
}

// TestOneHopGateWeak 档位 1 只在"词法饿着"时跑（词法候选 < MNEMO_ONEHOP_WEAK）。
func TestOneHopGateWeak(t *testing.T) {
	db := oneHopFixture(t)
	r := New(db)
	t.Setenv("MNEMO_ONEHOP", "1")
	t.Setenv("MNEMO_ONEHOP_TOP", "1")
	t.Setenv("MNEMO_ONEHOP_WEAK", "100") // 把门槛拉高 = 本轮算"饿着"
	if _, st, err := r.Recall(context.Background(), "沙箱", Options{Limit: 5, Snippet: 40}); err != nil {
		t.Fatal(err)
	} else if _, ok := st.Cands["onehop"]; !ok {
		t.Fatalf("饿着时该跑传播：%v", st.Cands)
	}
	t.Setenv("MNEMO_ONEHOP_WEAK", "0") // 门槛 0 = 永不"饿着"
	if _, st, err := r.Recall(context.Background(), "沙箱", Options{Limit: 5, Snippet: 40}); err != nil {
		t.Fatal(err)
	} else if _, ok := st.Cands["onehop"]; ok {
		t.Fatalf("不饿时不该跑传播：%v", st.Cands)
	}
}
